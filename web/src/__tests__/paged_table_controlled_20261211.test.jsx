// paged_table_controlled_20261211.test.jsx — PagedTable 受控分页行为锁（2026-12-11）。
//
// 历史缺陷：「列表显示会覆盖成第一页的值」——tdesign-react 1.18.3 的非受控分页在
// data 刷新（轮询/定时拉取）时会把当前页重切回 defaultCurrent（第 1 页）。
// 本文件锁住三条不变量，防止回退成非受控分页：
//   ① 翻到第 N 页后，data 以新数组身份刷新，当前页保持不变（不跳回第 1 页）；
//   ② total 变小时当前页被夹回合法范围（不停在空白页）；
//   ③ pagination={false} 原样透传（行数不够的表不分页）。
// 断言全部通过真实渲染 + 点击分页按钮驱动，不 mock tdesign 内部 hook。
// English: locks the controlled-pagination invariants behind the "list resets to page 1" fix.
import { afterEach, describe, expect, it } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import PagedTable from '../components/PagedTable.jsx'

// 构造行集：id/name 都带序号，便于断言「当前页看到的是哪几条」。
const mkRows = (n, offset = 0) => Array.from({ length: n }, (_, i) => ({
  id: offset + i + 1,
  name: `row-${offset + i + 1}`,
}))

const columns = [
  { colKey: 'id', title: 'ID' },
  { colKey: 'name', title: '名称' },
]

// 点击分页条上的页码按钮（tdesign 渲染成 .t-pagination__number，文本即页码）。
function clickPage(container, pageNo) {
  const items = Array.from(container.querySelectorAll('.t-pagination__number'))
  const target = items.find((el) => el.textContent.trim() === String(pageNo))
  expect(target, `找不到第 ${pageNo} 页按钮`).toBeTruthy()
  fireEvent.click(target)
}

afterEach(() => cleanup())

describe('PagedTable 受控分页（§PAGED-TABLE 2026-12-11）', () => {
  it('翻到第 2 页后 data 刷新（新数组身份）仍停在第 2 页，不回第 1 页', () => {
    const { container, rerender } = render(
      <PagedTable data={mkRows(25)} columns={columns} rowKey="id" pagination={{ pageSize: 10 }} />,
    )
    // 初始在第 1 页
    expect(screen.getByText('row-1')).toBeInTheDocument()

    clickPage(container, 2)
    // 切换后第 2 页的首行可见，第 1 页的行不在
    expect(screen.getByText('row-11')).toBeInTheDocument()
    expect(screen.queryByText('row-1')).toBeNull()

    // 模拟轮询刷新：内容相同但数组身份变化（旧实现正是在这里跳回第 1 页）
    rerender(
      <PagedTable data={mkRows(25)} columns={columns} rowKey="id" pagination={{ pageSize: 10 }} />,
    )
    expect(screen.getByText('row-11')).toBeInTheDocument()
    expect(screen.queryByText('row-1')).toBeNull()
  })

  it('total 变小（筛选后条数下降）时当前页被夹回合法范围，不停在空白页', () => {
    const { container, rerender } = render(
      <PagedTable data={mkRows(35)} columns={columns} rowKey="id" pagination={{ pageSize: 10 }} />,
    )
    clickPage(container, 4)
    expect(screen.getByText('row-31')).toBeInTheDocument()

    // 只剩 12 条 ⇒ 合法页码最多 2 页，当前页应从 4 夹到 2
    rerender(
      <PagedTable data={mkRows(12)} columns={columns} rowKey="id" pagination={{ pageSize: 10 }} />,
    )
    expect(screen.getByText('row-11')).toBeInTheDocument()
    expect(screen.queryByText('row-31')).toBeNull()
  })

  it('pagination={false} 原样透传：全量行一次渲染，不出现分页条', () => {
    const { container } = render(
      <PagedTable data={mkRows(25)} columns={columns} rowKey="id" pagination={false} />,
    )
    expect(screen.getByText('row-25')).toBeInTheDocument()
    expect(container.querySelector('.t-pagination')).toBeNull()
  })
})
