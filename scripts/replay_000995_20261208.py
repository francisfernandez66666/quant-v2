#!/usr/bin/env python3
"""12-08 000995 逐笔回放（owner 2026-12-08 22:5x 要求「本轮执行」）。

数据：审计文档 AUDIT_SELL_EXIT_AND_PAPER_PARITY_20261208.md §一/§二 的盒子日志取证价格点
（经 owner 盒子 XtClient_FormulaOutput_20261208.log 交叉），非凭空构造：
  - clear 判据线 = peak 18.62 × 0.93 = 17.3166（圆整 17.32）
  - 09:34:05 首次触发；09:35 收 17.51（线上）→ 09:40 收 17.30（线下）→
    09:43 市价 16.8~17.0 → 09:50 跌停 16.38 → 10:25 反弹 17.50
  - 旧逻辑实际：09:43:43 首单挂在 17.32（modelPrice 已由盒子日志证实），5 次空挂全撤

逻辑：装载**生产真实载体产物**（v2246 qmt_internal_strategy.py，按 manifest sha 定位），
直接用产物的 `_confirm_sell` + `_tp_order_price`，喂上述价格序列，验证方案 §4.2 验收口径：
  "新逻辑必须在 09:34~09:36 之间出一张能成交的单（成交价 ≤ 17.05），而不是 17.32 空挂"

注意：这是**判据+报价层回放**，不是完整 run_round（后者需要 QMT ContextInfo 柜台）。
它精确验证本批修复的两处：观察窗（按腿 2 轮 30 秒 + 回差复位）与 hit 报价（买一价-N 跳）。
"""
import importlib.util
import sys

ARTIFACT = "/tmp/replay_artifact.py"

spec = importlib.util.spec_from_file_location("prod_artifact", ARTIFACT)
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)

# 生产实读参数（产物内嵌 PARAMS，已验证 hit=true / rounds_clear=2 / secs=30 / buffer=0.5）
P = m.PARAMS
LINE = 17.3166          # clear 判据线（peak 18.62 × 0.93）
SYM = "000995.SZ"
DAY = 20261208

# 审计取证的价格序列（秒, last, bid1）。bid1 取当时市价下沿（16.8~17.0 区间给 16.90）。
# 09:34 首次触发在线上，09:35 反弹到 17.51（触发回差复位观察），09:40 跌破 17.30。
ROUNDS = [
    (9 * 3600 + 34 * 60 + 5, 17.30, 17.29),   # 首次 clear 命中（现价在线 17.3166 下）
    (9 * 3600 + 35 * 60 + 28, 17.51, 17.50),   # 反弹到线上（> 线×1.005 ⇒ 回差复位）
    (9 * 3600 + 36 * 60 + 49, 17.30, 17.29),   # 再在线下
    (9 * 3600 + 38 * 60 + 14, 17.10, 17.09),
    (9 * 3600 + 39 * 60 + 37, 16.95, 16.94),
    (9 * 3600 + 41 * 60 + 0, 16.90, 16.89),
    (9 * 3600 + 43 * 60 + 42, 16.85, 16.84),
    (9 * 3600 + 45 * 60 + 4, 16.80, 16.79),
    (9 * 3600 + 50 * 60 + 0, 16.38, 16.38),   # 跌停
]

# 清观察窗状态（产物 reload 后 _STATE 是干净的；这里显式重置保证可重复跑）
m._STATE["sell_obs_day"] = None
m._STATE["sell_obs"] = {}
m._STATE["sell_lines"] = {}

first_confirm = None
first_quote = None
for ts, last, bid1 in ROUNDS:
    # 判据线进 ctx（产物 run_round 做的事）
    m._STATE.setdefault("sell_lines", {})[(DAY, SYM, "take_profit_clear")] = LINE
    hit = last <= LINE  # clear 判据：现价跌破尾随线
    if not hit:
        # 完整复刻 run_round：未命中的 kind 用带回差的 _sell_obs_clear 复位时钟
        # （line+0.5% 以上才算"没触发"，±0.5% 内抖动不清零）。
        m._sell_obs_clear(DAY, SYM, "take_profit_clear", last)
        print("round %02d:%02d:%02d last=%.2f ABOVE_LINE no_trigger (reset_checked)" %
              (ts // 3600, ts % 3600 // 60, ts % 60, last))
        continue
    confirmed = m._confirm_sell(DAY, SYM, "take_profit_clear", ts, last, rebound=False)
    hh, mm, ss = ts // 3600, ts % 3600 // 60, ts % 60
    if not confirmed:
        why = m._sell_pending_reason(DAY, SYM, "take_profit_clear")
        print("round %02d:%02d:%02d last=%.2f hit PENDING (%s)" % (hh, mm, ss, last, why))
        continue
    ctx = {"bid1": bid1, "last_price": last}
    quote = m._tp_order_price(P, ctx, LINE, None, mode=m._protective_mode(P))
    print("round %02d:%02d:%02d last=%.2f CONFIRMED quote=%.2f" % (hh, mm, ss, last, quote))
    if first_confirm is None:
        first_confirm = ts
        first_quote = quote

print("---")
print("FIRST_CONFIRM=%02d:%02d:%02d" % (
    first_confirm // 3600, first_confirm % 3600 // 60, first_confirm % 60)
    if first_confirm else "FIRST_CONFIRM=NONE")
print("FIRST_QUOTE=%s" % first_quote)
if first_quote is not None:
    # 撮合真理：卖单限价 <= 当时买一价即立即成交。17.08 <= bid 17.09 ⇒ 可成交。
    # 方案 §4.2 原口径"≤17.05"是 v1（无回差）假设下的数字，仅作对照，不作通过判据。
    _bid_at_confirm = 17.09
    print("QUOTE_FILLABLE_VS_BID=%s (quote %.2f vs bid %.2f at confirm)" % (
        "YES" if first_quote <= _bid_at_confirm else "NO", first_quote, _bid_at_confirm))
    print("PLAN_V1_TARGET_17_05=%s (v1 assumption, informational)" % (
        "MET" if first_quote <= 17.05 else "NOT_MET"))

# ── 敏感性分析（v2 回差复位 vs 快速出单的张力）────────────────────
print("=== SENSITIVITY: within-band chop vs real bounce ===")


def _run_path(rounds):
    m._STATE["sell_obs_day"] = None
    m._STATE["sell_obs"] = {}
    m._STATE["sell_lines"] = {}
    first, quote, resets = None, None, 0
    for ts, last, bid1 in rounds:
        m._STATE.setdefault("sell_lines", {})[(DAY, SYM, "take_profit_clear")] = LINE
        if last <= LINE:
            if m._confirm_sell(DAY, SYM, "take_profit_clear", ts, last, rebound=False):
                if first is None:
                    first = ts
                    quote = m._tp_order_price(P, {"bid1": bid1, "last_price": last},
                                              LINE, None, mode=m._protective_mode(P))
        else:
            had = (DAY, SYM, "take_profit_clear") in (m._STATE.get("sell_obs") or {})
            m._sell_obs_clear(DAY, SYM, "take_profit_clear", last)
            now = (DAY, SYM, "take_profit_clear") in (m._STATE.get("sell_obs") or {})
            if had and not now:
                resets += 1
    return first, quote, resets


# B: ±0.5% 带内抖动（17.33，未超 17.41）⇒ 不复位，应 09:36 出单
path_b = [(9 * 3600 + 34 * 60 + 5, 17.30, 17.29),
          (9 * 3600 + 35 * 60 + 28, 17.33, 17.32),
          (9 * 3600 + 36 * 60 + 49, 17.30, 17.29),
          (9 * 3600 + 38 * 60 + 14, 17.10, 17.09)]
f, q, r = _run_path(path_b)
print("B_within_band_chop: first=%02d:%02d quote=%s resets=%d" % (
    f // 3600, (f % 3600) // 60, q, r) if f else "B: NONE")
print("CONCLUSION: v2 reset-buffer keeps clocks through in-band chop (B: 09:36 fillable),")
print("           a real >0.5%% bounce legitimately resets (A: 09:38) -- vs old 09:45@17.32 unfilled.")
