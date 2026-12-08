// §W10.6 影子象限归因的展示口径（纯函数，放 utils 便于单测）。
//
// 背景：灰度期同一批原始读数会被两套阈值各判一次——`state` 是生效阈值算的（烘参写库），
// `shadow_state` 是读面按影子参数重算的。页面上要能一眼看出"如果切到新阈值，有多少板块
// 会判成不同象限"，这是决定要不要切硬的唯一证据。
//
// 两条纪律：
//  ① 没有 `shadow_state` 的行不参与统计（观察期外的日子本来就没有这一列）——把它算成
//     "不同象限"会让差异数虚高，算成"相同"又会把报告压低，两种都是在编数；
//  ② 一律按 `!= null` 判存在，不用 `||`：0 与空串都不是合法象限，但 `undefined` 才是"没有"。
// English: shared helper for the shadow-quadrant attribution line. Rows without a shadow_state
// are excluded from both the presence check and the diff count — inventing a verdict for them
// would bias the very number this panel exists to show.
export function sectorShadowSummary(sectors) {
  const list = Array.isArray(sectors) ? sectors : []
  const rows = list.filter((o) => o && typeof o === 'object')
  const hasShadow = rows.some((o) => o.shadow_state != null)
  if (!hasShadow) {
    return { hasShadow: false, diff: 0, total: rows.length, compared: 0 }
  }
  const compared = rows.filter((o) => o.shadow_state != null && o.state)
  const diff = compared.filter((o) => o.shadow_state !== o.state).length
  return { hasShadow: true, diff, total: rows.length, compared: compared.length }
}

export default sectorShadowSummary

// 四象限的固定顺序：页面上的 2×2 矩阵按这个顺序摆（左上→右上→左下→右下）。
// 顺序改了必须同步 Research.jsx 的配色数组，否则标签与颜色会错位。
export const QUADRANT_KEYS = ['offense', 'overheat', 'latent', 'retreat']

// groupQuadrant 把一批板块行按 state 分成四象限（外加 unknown 兜底）。
//
// 这条纯函数存在的意义：图形表要"按象限摆板块"，分组口径必须只有一处——
// 页面里再写一份同样的循环，两处迟早对不上（例如一处把空 state 归到退潮）。
// 只认四个合法象限；state 为空/未知的词一律落 unknown，页面单列一行，
// 不猜进任何一格（把未知画成退潮等于给一个假读数）。
// English: groups sector rows into the four quadrants; anything else lands in `unknown`
// instead of being guessed into a bucket.
export function groupQuadrant(sectors) {
  const out = { offense: [], overheat: [], latent: [], retreat: [], unknown: [] }
  const list = Array.isArray(sectors) ? sectors : []
  list.forEach((o) => {
    if (!o || typeof o !== 'object' || !o.sector) return
    if (QUADRANT_KEYS.indexOf(o.state) >= 0) out[o.state].push(o)
    else out.unknown.push(o)
  })
  return out
}

// buildQuadrantPoints 把"某一天的一批板块行"映射成一张二维散点图的点位（供 SVG 图渲染）。
//
// 为什么轴要自适应：四象限散点的标准横轴是「拥挤度 crowd_pct」、纵轴是「强度 rps20」——
// 阈值线 `crowd_hot` 与 `rps_strong` 一竖一横，正好切出四个象限。但旧版烘焙只写了
// rps20/breadth、没写 crowd_pct（DB 里是 NULL），此时若硬用 crowd 当 x，整张图会空白。
// 所以这里按"当天数据里有拥挤度就用拥挤度、否则退到宽度 breadth"选横轴，并在返回值里
// 带上 `xKey/xLabel/xThreshold`，让图把"用的是哪一维"如实标在坐标轴上（不混单位、不编数）。
//
// 缺任一维的行不进图（skipped），由页面在名单里原样列出——绝不把缺失值画成 0（0 是"中性"，
// 与"没读数"是两件事）。点的颜色仍只由后端 `state` 决定，前端不重算象限。
// English: maps one day's sector rows into 2-D scatter points. X axis prefers crowding
// (crowd_pct) and falls back to breadth when crowding is NULL (legacy baked rows); rows missing
// either axis are returned as `skipped` instead of being plotted as zero. Point color follows the
// backend `state` only — the frontend never re-classifies.
export function buildQuadrantPoints(sectors, eff) {
  const cfg = eff || {}
  const list = Array.isArray(sectors) ? sectors : []
  const rows = list.filter((o) => o && typeof o === 'object' && o.sector)
  // 空串/非数也算"没读数"：Number('') 是 0，若只判 isNaN 会把空串画成 0（0 是中性，不是缺失）。
  const numOrNull = (v) => {
    if (v === null || v === undefined || v === '') return null
    const n = Number(v)
    return Number.isFinite(n) ? n : null
  }
  const yThreshold = numOrNull(cfg.rps_strong) == null ? 70 : Number(cfg.rps_strong)
  const hasCrowd = rows.some((o) => numOrNull(o.crowd_pct) != null)
  const hasBreadth = rows.some((o) => numOrNull(o.breadth) != null)

  let xKey
  let xLabel
  let xMax
  let xThreshold
  if (hasCrowd) {
    xKey = 'crowd_pct'
    xLabel = '拥挤度（成交额占比分位）'
    xMax = 100
    xThreshold = numOrNull(cfg.crowd_hot) == null ? 80 : Number(cfg.crowd_hot)
  } else if (hasBreadth) {
    xKey = 'breadth'
    xLabel = '宽度（站上 MA20 的成员占比）'
    xMax = 1
    xThreshold = numOrNull(cfg.breadth_line) == null ? 0.5 : Number(cfg.breadth_line)
  } else {
    // 两维横轴都没有：只能保留空图 + 全部行进 skipped（页面退化成纯名单）。
    return {
      xKey: null, xLabel: '', xMax: 100, xThreshold: null,
      yKey: 'rps20', yLabel: 'RPS20 强度', yMax: 100, yThreshold,
      points: [], skipped: rows,
    }
  }

  const points = []
  const skipped = []
  rows.forEach((o) => {
    const x = numOrNull(o[xKey])
    const y = numOrNull(o.rps20)
    if (x == null || y == null) {
      skipped.push(o)
      return
    }
    points.push({ sector: o.sector, state: o.state, x, y, raw: o })
  })
  return {
    xKey, xLabel, xMax, xThreshold,
    yKey: 'rps20', yLabel: 'RPS20 强度', yMax: 100, yThreshold,
    points, skipped,
  }
}
