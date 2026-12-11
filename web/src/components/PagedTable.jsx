// PagedTable.jsx — 受控分页表格封装（2026-12-11）。
//
// 背景：tdesign-react 1.18.3 的 Table 在「非受控分页」（pagination 里没有 current）时，
// usePagination 的效应依赖 updateDataSourceAndPaginate（随 data.length/data 身份变化重建），
// 每次列表轮询刷新都会把 dataSource 重新切回 defaultCurrent（默认第 1 页）——于是用户刚翻到
// 第 3 页、几秒后屏上又变回第 1 页的数据（「列表显示会覆盖成第一页的值」）。
//
// 修法：把分页变成受控——由本组件持有 current/pageSize，并显式下发 current + onChange。
// 受控分支的效应按 pagination.current 切片，刷新只会重切当前页，不会再跳回第 1 页。
//
// 关键：受控效应的依赖里包含 pagination **对象身份**，若每次渲染都新建分页对象会
// 「setDataSource(新数组) → 重渲染 → 新对象 → 效应」无限循环。所以这里用 useMemo 把
// 合并后的分页对象做成**引用稳定**的（键只用稳定标量），onChange 用 useCallback。

import React, { useCallback, useMemo, useState } from 'react'
import { Table } from 'tdesign-react'

// 只把「配置型」键并入受控对象：排掉会由本组件接管的 current/pageSize/total/onChange。
function mergePagination(cfg, current, pageSize, total, onChange) {
  const {
    current: _c,
    defaultCurrent: _dc,
    pageSize: _ps,
    defaultPageSize: _dps,
    total: _t,
    onChange: _oc,
    ...rest
  } = cfg || {}
  return { ...rest, current, pageSize, total, onChange }
}

export default function PagedTable({ pagination, data, ...rest }) {
  const cfg = pagination && typeof pagination === 'object' ? pagination : {}

  // 初次页大小：优先显式 pageSize，其次 defaultPageSize，最后 tdesign 缺省 10。
  const initialPageSize = cfg.pageSize ?? cfg.defaultPageSize ?? 10
  const [page, setPage] = useState(() => ({ current: cfg.current ?? 1, pageSize: initialPageSize }))

  // total 缺省时用内存行集的长度（这些表都是前端全量持有、由 tdesign 本地切片）。
  const total = typeof cfg.total === 'number' ? cfg.total : (Array.isArray(data) ? data.length : 0)

  // 总行数变少（例如筛选/轮询后条数下降）时把当前页夹回合法范围，避免停在空白页。
  const pageCount = Math.max(1, Math.ceil(total / Math.max(1, page.pageSize)))
  const current = Math.min(page.current, pageCount)

  const onChange = useCallback((pageInfo) => {
    setPage((p) => ({
      current: pageInfo?.current ?? p.current,
      pageSize: pageInfo?.pageSize ?? p.pageSize,
    }))
  }, [])

  // 稳定键：把配置里会变的标量序列化成字符串；函数型键（onChange 等）不参与。
  const cfgKey = useMemo(
    () => JSON.stringify(cfg, (k, v) => (typeof v === 'function' ? undefined : v)),
    [cfg],
  )

  // 引用稳定的受控分页对象：键都是标量，配置没变、页没变时对象身份不变。
  const controlled = useMemo(
    () => mergePagination(cfg, current, page.pageSize, total, onChange),
    [cfgKey, current, page.pageSize, total, onChange], // eslint-disable-line react-hooks/exhaustive-deps
  )

  // 调用方可以显式传 pagination={false}（例如「行数不够就不分页」的条件表）：
  // 此时原样透传 false，不启用受控分页。hooks 必须无条件先执行，故放在最后判。
  if (pagination === false) {
    return <Table {...rest} data={data} pagination={false} />
  }

  return <Table {...rest} data={data} pagination={controlled} />
}
