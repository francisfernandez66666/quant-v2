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
