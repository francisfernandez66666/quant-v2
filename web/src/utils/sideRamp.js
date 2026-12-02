// sideRamp.js — D7（2026-11-25 / 2026-12-02）动态仓位释放档的**唯一文案源**。
//
// 为什么单开一个纯函数而不是写在卡片里：目标仓位那行的 hint 已经有 MS，
// 再加一句释放档位就会变成两处各拼一句话（一处说「35%」、另一处说「熊市上午」），
// 读的人无法判断它们是不是同一件事。数值只认后端给的 `target_ramp`，
// 前端**不持有任何档位阈值**（熊市上午 0.35、下午 0.50、牛市 1.15、满额 1.00 全住在 carrier_knobs.go）。
//
// ★ 2026-12-02 owner 裁决：牛熊由净流入+量能定，不由时段定 ⇒ 牛市只有一个档
// `ramp_bull`（1.15），它**大于 100%**（ramp 乘在天花板之外，可到总资产 115%，
// 实际仍受可用现金约束）。所以这里不能再用"压制到百分之多少"的口吻，
// 也不能沿用 `ramp <= 1` 的旧判据——否则牛市那行会静默消失（读面看起来像满额）。
//
// 关闭时（`ramp_off`）与熊市满额后（`ramp_full`）一律返回空串 ⇒ 卡片不渲染这一行：
// 这两种状态下 D7 对目标仓位没有约束，写一句话只会让人以为仓位还被压着。
//
// English: the single copy source for the D7 release readout. Values come from the
// frame (`target_ramp`); this file owns no thresholds. Bull has one clock-free cell
// (1.15) since 2026-12-02, which is deliberately above 100%.

const AM_SUFFIX = '，13:00 无坏信号升至下午档，14:00 满额';
const PM_SUFFIX = '，14:00 满额';

/**
 * rampModeLabel 只给档位名，不加时间线后缀；供"时段开放比例"那行复用。
 * 旧帧里的 `ramp_bull_am/pm` 仍认（盒子可能还没换参数），文案降级成"牛市档"。
 */
export function rampModeLabel(src) {
  const s = String(src || '')
  if (s === 'ramp_bull' || s === 'ramp_bull_am' || s === 'ramp_bull_pm') return '牛市档'
  if (s === 'ramp_bear_am') return '熊市上午档'
  if (s === 'ramp_bear_pm') return '熊市下午档'
  return '满额档'
}

/**
 * sideRampHint 把资金帧的 target_ramp / target_ramp_src 拼成一行小字。
 * @param {object|null|undefined} funds /api/funds/today 的 live.funds
 * @returns {string} 空串＝不渲染（D7 关闭 / 熊市已满额 / 读数缺失）
 */
export function sideRampHint(funds) {
  const src = String((funds && funds.target_ramp_src) || '');
  const ramp = Number(funds && funds.target_ramp);
  if (!Number.isFinite(ramp) || ramp <= 0) return '';
  // 牛市单格（新口径）：可以大于 1，文案说"倍率"而不是"释放百分比"。
  if (src === 'ramp_bull') {
    const pct = Math.round(ramp * 100);
    return `牛市按目标 ${pct}% 释放（牛熊由净流入+量能判定，不看时段；受可用现金约束）`;
  }
  // 旧帧兼容：牛市曾经的 am/pm 两档（1.00 = 满额，不出文案）。
  if (src === 'ramp_bull_am' || src === 'ramp_bull_pm') {
    if (ramp > 1) return '';
    return `今日按 ${Math.round(ramp * 100)}% 释放（牛市档，旧口径）`;
  }
  // 熊市分时三档：只有正在压制的 am/pm 才出文案。
  if (!/^ramp_bear_(am|pm)$/.test(src)) return '';
  if (ramp > 1) return '';
  const pct = Math.round(ramp * 100);
  const half = src.endsWith('_am') ? '上午' : '下午';
  const tail = src.endsWith('_am') ? AM_SUFFIX : PM_SUFFIX;
  return `今日按 ${pct}% 释放（熊市${half}档）${tail}`;
}
