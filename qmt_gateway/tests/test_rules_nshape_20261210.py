#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""rules_nshape 行为锁（§CLOUD-BOX-UNIFY ITEM-10，2026-12-10）。

这份用例回答四个问题，缺一个这条腿就不算接上：
  1. **命中**：D1>0 + 总分过线 + 时间优先级够强 ⇒ 真的出买单（kind/short_code/qty 都对）；
  2. **不命中**：总分不足 / 优先级不足 / 情绪硬闸 ⇒ None，且**说得出原因**（不是静默）；
  3. **缺读数弃权**：没有 D1 烘参、没有 bars、时间轴不可读 ⇒ None + 具名原因（绝不猜 0）；
  4. **判据来自烘参**：改一枚 params 就改判定（阈值写死在代码里的话，这条会红）。

另加两条静态锁：
  * 模块必须纯 ASCII（GBK 终端会把非 ASCII 静默变 '?'）；
  * 源码里读到的每一个 params 键都必须在 N_SHAPE_PARAM_KEYS 台账里（台账是构建闸 g9 与
    derive --check 的共同尺子，漏一枚就是"代码在、阈值没烘"的老形状）。

参数一律取**仓库现烘的参数文件**（qmt_gateway/local_executor_params.json），不手抄一份数字：
用例要证明的是"烘出来的这套数会让规则怎么动"，抄一份就等于换了被测对象。
"""

import json
import os
import re
import sys

_GATEWAY_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, _GATEWAY_DIR)

import pytest  # noqa: E402

import rules_nshape  # noqa: E402

MODULE_PATH = os.path.join(_GATEWAY_DIR, "rules_nshape.py")
PARAMS_PATH = os.path.join(_GATEWAY_DIR, "local_executor_params.json")


def baked_params():
    """现烘参数（深拷贝一层：用例会改顶层键）。"""
    with open(PARAMS_PATH, "r", encoding="utf-8") as handle:
        return json.load(handle)["params"]


def make_bars(last_is_today=True, a_high=12.0, a_low=10.0, a_close=11.0,
              prev_close=10.5, a_vol=100000.0, tail_vol=5000.0, n=25):
    """造一段日线：n-2 根背景 + 前日 + 昨日(A波) [+ 今日未完成 bar]。

    A 波 = 倒数第二根（Go buildWaveA 取 kl[len-2]）；last_is_today=True 时
    载体 ctx 的最后一根就是今日未完成 bar，A 波落在倒数第二根。
    """
    bars = []
    for _ in range(n - 2):
        bars.append({"open": 9.8, "high": 10.0, "low": 9.7, "close": 9.9, "volume": 80000.0})
    bars.append({"open": 9.9, "high": prev_close, "low": 9.8,
                 "close": prev_close, "volume": 90000.0})
    bars.append({"open": prev_close, "high": a_high, "low": a_low,
                 "close": a_close, "volume": a_vol})
    if last_is_today:
        bars.append({"open": 11.0, "high": 11.3, "low": 10.9,
                     "close": 11.2, "volume": tail_vol})
    return bars


def base_ctx(**over):
    """命中形态的基线：D1=40、竞价 +2%、黄金回调区、黄金窗口 09:50。"""
    ctx = {
        "symbol": "000001.SZ",
        "hhmm": 950,
        "last_price": 11.2,
        "volume": 5000.0,
        "day_open": 11.22,
        "index_change_pct": 1.0,
        "news_event_score": 40.0,
        "emotion_phase": "启动",
        "is_leader": False,
        "bars": make_bars(),
        "last_bar_is_today": True,
    }
    ctx.update(over)
    return ctx


def test_hit_produces_buy_signal():
    """D1=40 + 竞价 15 + 黄金回撤 12 = 67 ≥ 60，09:50 优先级 100 ⇒ 出买单。"""
    params = baked_params()
    ctx = base_ctx()
    sig = rules_nshape.rule_n_shape(params, ctx)
    assert sig is not None
    assert sig["kind"] == "n_shape"
    assert sig["side"] == "buy"
    assert sig["symbol"] == "000001.SZ"
    assert sig["short_code"] == "NS000001"          # 短码 NS + 代码头（幂等键）
    assert sig["price"] == pytest.approx(11.2)
    # 20000 / 11.2 = 1785.7 → 17 手 → 1700 股（make_signal 按手取整）
    assert sig["qty"] == 1700
    # 2026-12-16 单位修正：量比腿（D2b/D4b）在两侧同批修正后开始真实计分，
    # 夹具从 40+15+12+0=67 变为 40+15+12+量比腿 1.909（D2b 4.0? 按夹具实际占比折算）。
    assert sig["score"] == pytest.approx(68.90909090909088)
    assert sig["threshold"] == params["n_shape_threshold"]


def test_total_below_threshold_declines_with_reason():
    """D1 只有 5 分：总分不足 ⇒ None，原因点名 total_below_threshold。"""
    params = baked_params()
    ctx = base_ctx(news_event_score=5.0)
    assert rules_nshape.rule_n_shape(params, ctx) is None
    assert ctx.get("_n_shape_skip") == "total_below_threshold"


def test_priority_below_strong_declines():
    """14:40 的优先级只剩 67.5 → 67（< strong_min 80）⇒ 过线也不买（Go 的 §N-RELAX）。"""
    params = baked_params()
    ctx = base_ctx(hhmm=1440)
    assert rules_nshape.rule_n_shape(params, ctx) is None
    assert ctx.get("_n_shape_skip") == "priority_below_strong"
    # 同一形态在 10:30 仍可开仓（base 85），证明拒绝来自时间窗而不是别的闸。
    ok = base_ctx(hhmm=1030)
    assert rules_nshape.rule_n_shape(params, ok) is not None


def test_clock_string_spelling_scores_same_as_int():
    """生产 ctx["hhmm"] 是 'HH:MM' 字符串（hhmm_now），Go 判据用 HHMM 整数。

    2026-12-11 现场：盒上 rule_abstain 全是 n_shape:clock_absent=993，因为
    rule_n_shape 只认 int 而 ctx 传的是字符串——用例当时传 int 950 所以全绿。
    这条锁住"两种写法同分"，它是那次静默失效的行为腿。
    """
    params = baked_params()
    as_int = base_ctx(hhmm=950)
    as_text = base_ctx(hhmm="09:50")
    sig_int = rules_nshape.rule_n_shape(params, as_int)
    sig_text = rules_nshape.rule_n_shape(params, as_text)
    assert sig_int is not None and sig_text is not None
    assert sig_text["score"] == pytest.approx(sig_int["score"])
    assert sig_text["symbol"] == sig_int["symbol"]
    assert sig_text["qty"] == sig_int["qty"]

    # 时间窗判据同理：14:40 的两种写法都该判"优先级不足"。
    late_int = base_ctx(hhmm=1440)
    late_text = base_ctx(hhmm="14:40")
    assert rules_nshape.rule_n_shape(params, late_int) is None
    assert rules_nshape.rule_n_shape(params, late_text) is None
    assert late_text.get("_n_shape_skip") == "priority_below_strong"


def test_clock_malformed_values_decline_not_guess():
    """读不出时间就弃权（clock_absent）：空串/越界/bool/小数/非数字都不许猜。"""
    params = baked_params()
    for bad in ("", " ", "25:00", "09:60", "9:7x", "abc", "0950:00",
                True, False, 950.5, [950], None):
        ctx = base_ctx(hhmm=bad)
        assert rules_nshape.rule_n_shape(params, ctx) is None, bad
        assert ctx.get("_n_shape_skip") == "clock_absent", bad


def test_clock_helper_accepts_both_spellings():
    """_ns_hhmm 是两种写法的唯一收敛点（纯解析，不读钟）。"""
    parse = rules_nshape._ns_hhmm
    assert parse(950) == 950
    assert parse("09:50") == 950
    assert parse("9:50") == 950
    assert parse("0930") == 930
    assert parse(" 09:50 ") == 950
    assert parse(950.0) == 950
    assert parse(True) is None
    assert parse(950.5) is None
    assert parse("") is None
    assert parse("23:60") is None
    assert parse("24:00") is None
    assert parse(None) is None


def test_emotion_block_uses_baked_tokens():
    """情绪硬闸字样来自烘参（衰退），命中即弃权——中文字面量不许写在 py 里。"""
    params = baked_params()
    token = params["n_shape_emotion_tokens"]["block"][0]
    ctx = base_ctx(emotion_phase=token)
    assert rules_nshape.rule_n_shape(params, ctx) is None
    assert ctx.get("_n_shape_skip") == "emotion_block"


def test_d1_absent_declines_instead_of_scoring_zero():
    """没有 D1 烘参 ⇒ 弃权（d1_absent）。写 0 会让"没数据"伪装成"今天没信号"。"""
    params = baked_params()
    ctx = base_ctx()
    ctx.pop("news_event_score")
    assert rules_nshape.rule_n_shape(params, ctx) is None
    assert ctx.get("_n_shape_skip") == "d1_absent"


def test_negative_d1_declines():
    """LLM 判定利空（负分）⇒ 硬闸不过（Go: d1<0 提前返回）。

    §NSHAPE-LIVE-D1（2026-12-26）：LIVE 四态下负分推断为 negative，弃权原因 d1_negative；
    legacy（d1_semantics=0）保持 d1_not_positive。
    """
    params = baked_params()
    ctx = base_ctx(news_event_score=-12.0)
    assert rules_nshape.rule_n_shape(params, ctx) is None
    assert ctx.get("_n_shape_skip") == "d1_negative"
    # legacy 对照：显式关闭四态语义
    legacy = dict(params)
    legacy["n_shape_d1_semantics"] = 0
    ctx_legacy = base_ctx(news_event_score=-12.0)
    assert rules_nshape.rule_n_shape(legacy, ctx_legacy) is None
    assert ctx_legacy.get("_n_shape_skip") == "d1_not_positive"


def test_missing_bars_not_in_candidate_pool():
    """没有日线 ⇒ 不进入 n_shape 候选池，且不记 bars_absent 弃权。

    2026-12-14 §PRECALC-TRIM：precalc 只保留候选集 bars，缺 bars 的票若仍记弃权，
    rule_abstain 会被 700+ 条淹没，真正的数据质量问题看不见。
    """
    params = baked_params()
    ctx = base_ctx(bars=[])
    assert rules_nshape.rule_n_shape(params, ctx) is None
    assert ctx.get("_n_shape_skip") is None


def test_bar_axis_unreadable_declines():
    """时间轴不可读 ⇒ 弃权并点名（不许把昨日当今日）。"""
    params = baked_params()
    ctx = base_ctx(last_bar_is_today=None)
    assert rules_nshape.rule_n_shape(params, ctx) is None
    assert ctx.get("_n_shape_skip") == "bar_axis_unknown"


def test_threshold_is_params_driven():
    """把门槛抬到 200 ⇒ 同一形态不再出单（证明判据来自烘参而非写死）。"""
    params = baked_params()
    params["n_shape_threshold"] = 200.0
    ctx = base_ctx()
    assert rules_nshape.rule_n_shape(params, ctx) is None
    assert ctx.get("_n_shape_skip") == "total_below_threshold"


def test_d2_volume_ratio_unit_fixed_both_sides():
    """2026-12-16 单位修正（云/盒同批）：量比 = 手 / (股/100)，15000 手对 10 万手均量
    在 09:50 时间进度下限 0.1 下 ratio=1.5，落 1.2~1.8 档得 4 分。"""
    params = baked_params()
    score = rules_nshape._ns_d2(
        params,
        auction_chg_pct=0.0,
        cum_vol=15000.0,
        avg_daily_vol=100000.0 * params["n_shape_shares_per_lot"],
        ttime=950,
        stock_chg=0.0,
        bench_chg=0.0,
    )
    assert score == pytest.approx(4.0)


def test_d2_excess_unit_fixed_golden():
    """D2c 双向 golden：基准 +2%、个股 +1% ⇒ 超额 -1% ⇒ 0 分；
    基准 -2%、个股 0% ⇒ 超额 +2% ⇒ 2/3*7 ≈ 4.67（不再恒 7 也不再恒 0）。"""
    params = baked_params()
    common = dict(cum_vol=0.0, avg_daily_vol=0.0, ttime=950, auction_chg_pct=0.0)
    up = rules_nshape._ns_d2(params, stock_chg=0.01, bench_chg=2.0, **common)
    assert up == pytest.approx(0.0)
    down = rules_nshape._ns_d2(params, stock_chg=0.0, bench_chg=-2.0, **common)
    assert down == pytest.approx(7.0 * (2.0 / 3.0), abs=1e-6)


def test_d2_auction_bands():
    """竞价三档：理想区 15 / 过高 10 / 低开 2（与 scorer.go calcD2 同档）。"""
    params = baked_params()
    common = dict(cum_vol=0.0, avg_daily_vol=0.0, ttime=950, stock_chg=0.0, bench_chg=0.0)
    assert rules_nshape._ns_d2(params, 2.0, **common) == pytest.approx(15.0)
    assert rules_nshape._ns_d2(params, 7.0, **common) == pytest.approx(10.0)
    assert rules_nshape._ns_d2(params, -1.0, **common) == pytest.approx(2.0)
    assert rules_nshape._ns_d2(params, 0.5, **common) == pytest.approx(0.0)


def test_d3_fibonacci_bands():
    """D3 无 PE 兜底：黄金回撤区 12 / 浅回调 16 / 深回调 8（MaxD3=20 的比例档）。"""
    params = baked_params()
    assert rules_nshape._ns_d3(params, 12.0, 10.0, 11.2) == pytest.approx(12.0)  # depth 0.40
    assert rules_nshape._ns_d3(params, 12.0, 10.0, 11.5) == pytest.approx(16.0)  # depth 0.25
    assert rules_nshape._ns_d3(params, 12.0, 10.0, 10.6) == pytest.approx(8.0)   # depth 0.70
    assert rules_nshape._ns_d3(params, 12.0, 10.0, 9.0) == pytest.approx(0.0)    # depth 1.50


def test_priority_windows():
    """时间优先级：竞价段不可开、黄金窗口 100、11:30 衰减到 75、午后逐格下滑。"""
    params = baked_params()
    prio = rules_nshape._ns_priority
    assert prio(params, 915, "") == (70, False)     # 9:15~9:20 只提醒
    assert prio(params, 925, "") == (100, True)     # 黄金窗口
    assert prio(params, 1000, "") == (90, True)     # 10:00 起每半小时 -5
    assert prio(params, 1100, "") == (80, True)
    assert prio(params, 1130, "") == (75, False)
    assert prio(params, 1300, "") == (90, True)
    assert prio(params, 1430, "") == (67, False)
    assert prio(params, 903, "") == (-1, False)     # 盘前
    # 退潮扣 30（地板 10）、高潮扣 20（地板 20），字样取自烘参。
    tokens = params["n_shape_emotion_tokens"]
    assert prio(params, 1000, tokens["retreat"]) == (60, False)
    assert prio(params, 1000, tokens["climax"]) == (70, False)


def test_module_is_pure_ascii():
    """产物要跑在 GBK 终端上：模块源码必须逐字节纯 ASCII。"""
    with open(MODULE_PATH, "rb") as handle:
        raw = handle.read()
    bad = [i for i, b in enumerate(raw) if b > 127]
    assert not bad, "rules_nshape.py 含非 ASCII 字节 offset=%d" % (bad[0] if bad else -1)


def test_every_params_key_is_declared():
    """源码读的每一枚 params 键都必须在 N_SHAPE_PARAM_KEYS 台账里。

    台账是构建闸 g9 与 derive --check 的共同尺子：漏登记一枚，产物第一次调用就 KeyError，
    而 --check 还会说绿（"代码在、阈值没烘"的 11-04 形状）。
    """
    with open(MODULE_PATH, "r", encoding="utf-8") as handle:
        source = handle.read()
    used = set(re.findall(r'params\["([a-z0-9_]+)"\]', source))
    declared = set(rules_nshape.N_SHAPE_PARAM_KEYS)
    assert used, "没解析到任何 params 读取（正则或代码形状变了）"
    assert used <= declared, "未登记的 params 键：%s" % sorted(used - declared)


def test_baked_params_carry_every_declared_key():
    """台账里的每一枚都真的烘进了参数文件（g9 的同一判据，提前在仓库侧看到）。"""
    params = baked_params()
    missing = sorted(k for k in rules_nshape.N_SHAPE_PARAM_KEYS if k not in params)
    assert not missing, "参数文件缺键：%s" % missing


# ---------------------------------------------------------------------------
# §NSHAPE-EVENT-QUANT 2026-12-24 additions (P0: five states, threshold_zero,
# calibration, minute MACD helper, min-one-lot + order cap ledger).
# ---------------------------------------------------------------------------

def test_d1_five_states_reasons():
    """Semantics switch on: each D1 state declines with its own named reason.

    §NSHAPE-LIVE-D1：显式关闭 zero_neutral 锁住 neutral 被拦截分支；
    zero_neutral=1 的 live 行为由 test_d1_neutral_zero_neutral_and_threshold_zero 覆盖。
    """
    params = baked_params()
    params["n_shape_d1_semantics"] = 1
    params["n_shape_d1_zero_neutral"] = 0
    cases = [
        ({"news_event_score": -12.0, "news_event_state": "negative"}, "d1_negative"),
        ({"news_event_score": 40.0, "news_event_state": "pending"}, "d1_pending"),
        ({"news_event_state": "absent"}, "d1_absent"),
        ({"news_event_score": 0.0, "news_event_state": "neutral"}, "d1_neutral_blocked"),
    ]
    for over, want in cases:
        ctx = base_ctx(**over)
        assert rules_nshape.rule_n_shape(params, ctx) is None, want
        assert ctx.get("_n_shape_skip") == want, (want, ctx.get("_n_shape_skip"))
    # positive passes as before
    ok = base_ctx(news_event_score=40.0, news_event_state="positive")
    assert rules_nshape.rule_n_shape(params, ok) is not None
    assert ok.get("_n_shape_state") == "positive"


def test_d1_neutral_zero_neutral_and_threshold_zero():
    """neutral + zero_neutral: only threshold_zero decides; 0 falls back to 60."""
    base = baked_params()
    base["n_shape_d1_semantics"] = 1
    base["n_shape_d1_zero_neutral"] = 1
    # Base fixture non-D1 total = 28.9090909...
    for tz, should_pass in ((28.0, True), (29.0, False), (0.0, False), (40.0, False)):
        params = dict(base)
        params["n_shape_threshold_zero"] = tz
        ctx = base_ctx(news_event_score=0.0, news_event_state="neutral")
        sig = rules_nshape.rule_n_shape(params, ctx)
        if should_pass:
            assert sig is not None, (tz, ctx.get("_n_shape_skip"))
            assert sig["score"] == pytest.approx(28.909090909090885)
            assert sig["threshold"] == pytest.approx(28.0)
        else:
            assert sig is None, tz
            assert ctx.get("_n_shape_skip") == "total_below_threshold"


def test_d1_state_classify_falls_back_on_malformed_state():
    """Malformed/unknown state tokens fall back to score sign, never guess a veto."""
    st = rules_nshape._ns_d1_state
    assert st({"news_event_state": " positive ", "news_event_score": -5}) == "positive"
    assert st({"news_event_state": "bogus", "news_event_score": 12}) == "positive"
    assert st({"news_event_state": "bogus", "news_event_score": -1}) == "negative"
    assert st({"news_event_state": "bogus", "news_event_score": 0}) == "neutral"
    assert st({"news_event_score": None}) == "absent"


def test_d1_calibration_golden():
    """prob=base+(d1/40)*slope; d1'=prob*40: d1=20 -> 0.4 -> 16."""
    params = baked_params()
    params["n_shape_d1_calibration"] = 1
    params["n_shape_threshold"] = 40.0
    ctx = base_ctx(news_event_score=20.0)
    sig = rules_nshape.rule_n_shape(params, ctx)
    assert sig is not None, ctx.get("_n_shape_skip")
    assert sig["score"] == pytest.approx(16.0 + 28.909090909090885)
    # Switch off leaves D1=20 untouched (48.909...).
    params_off = dict(params)
    params_off["n_shape_d1_calibration"] = 0
    ctx2 = base_ctx(news_event_score=20.0)
    sig2 = rules_nshape.rule_n_shape(params_off, ctx2)
    assert sig2 is not None
    assert sig2["score"] == pytest.approx(20.0 + 28.909090909090885)


def test_ns_ema_and_macd_golden_and_insufficient():
    """MACD helper golden values + insufficient series returns None."""
    ema = rules_nshape._ns_ema([10.0, 10.5, 10.2, 11.0, 10.8], 3)
    assert ema[0] is None and ema[1] is None
    assert ema[2] == pytest.approx(10.233333333333333)
    assert ema[3] == pytest.approx(10.616666666666667)
    closes = [10.0, 10.5, 10.2, 11.0, 10.8, 11.5, 12.1, 11.7, 12.5, 12.9,
              12.2, 13.1, 13.5, 12.8, 13.9]
    got = rules_nshape._ns_macd(closes, 3, 5, 2)
    assert got["dif"] == pytest.approx(0.2533602203486449)
    assert got["dea"] == pytest.approx(0.2315279804806339)
    assert got["bar"] == pytest.approx(0.043664479736022055)
    assert rules_nshape._ns_macd([1.0, 2.0, 3.0], 3, 5, 2) is None
    assert rules_nshape._ns_macd([1.0, float("nan")] * 10, 3, 5, 2) is None


def test_ns_macd_state_readout_on_ctx():
    """ctx MACD readings mark present / insufficient / absent readout state."""
    params = baked_params()
    ctx = base_ctx(minute_macd_dif=0.5, minute_macd_dea=0.2)
    sig = rules_nshape.rule_n_shape(params, ctx)
    assert sig is not None
    assert ctx.get("_n_shape_macd_state") == "present"
    ctx2 = base_ctx(minute_macd_state="insufficient")
    rules_nshape.rule_n_shape(params, ctx2)
    assert ctx2.get("_n_shape_macd_state") == "insufficient"
    ctx3 = base_ctx()
    rules_nshape.rule_n_shape(params, ctx3)
    assert ctx3.get("_n_shape_macd_state") == "absent"


def test_min_one_lot_fallback_and_order_cap():
    """min-one-lot: buy amount < 1 lot -> buy exactly one lot unless cap < lot cost."""
    # 单笔帽小于一手成本：拒单并落 signal_below_one_lot_cap 读数。
    params = baked_params()
    params["n_shape_min_one_lot"] = 1
    params["ladder_buy_amount"] = 5.0
    cap = params["lot_size"] * 11.2
    params["max_order_amount"] = cap - 1.0
    ctx = base_ctx()
    assert rules_nshape.rule_n_shape(params, ctx) is None
    assert ctx.get("_n_shape_skip") == "signal_below_one_lot_cap"
    assert ctx.get("_n_shape_signal_fail") == "signal_below_one_lot_cap"
    fail_info = ctx.get("_n_shape_signal_fail_info") or {}
    assert fail_info.get("reason") == "signal_below_one_lot_cap"
    assert fail_info.get("price") == pytest.approx(11.2)
    assert fail_info.get("one_lot_cost") == pytest.approx(cap)
    assert fail_info.get("ladder_buy_amount") == pytest.approx(5.0)
    assert fail_info.get("max_order_amount") == pytest.approx(cap - 1.0)
    # 旧档（开关 0）仍拒 signal_unbuildable，但同样记录失败读数。
    params_legacy = dict(params)
    params_legacy["n_shape_min_one_lot"] = 0
    ctx_legacy = base_ctx()
    assert rules_nshape.rule_n_shape(params_legacy, ctx_legacy) is None
    assert ctx_legacy.get("_n_shape_skip") == "signal_unbuildable"
    assert ctx_legacy.get("_n_shape_signal_fail") == "below_one_lot"
    legacy_info = ctx_legacy.get("_n_shape_signal_fail_info") or {}
    assert legacy_info.get("reason") == "below_one_lot"
    assert legacy_info.get("price") == pytest.approx(11.2)
    assert legacy_info.get("one_lot_cost") == pytest.approx(cap)
    assert legacy_info.get("ladder_buy_amount") == pytest.approx(5.0)
    # Cap covers one lot -> returns exactly one lot.
    params_ok = dict(params)
    params_ok["max_order_amount"] = cap + 1.0
    ctx2 = base_ctx()
    sig = rules_nshape.rule_n_shape(params_ok, ctx2)
    assert sig is not None, ctx2.get("_n_shape_skip")
    assert sig["qty"] == int(params_ok["lot_size"])
    assert sig["amount"] == pytest.approx(cap)
    # Fallback branch: amount must equal round(qty*price,2), not ladder_buy_amount.
    assert sig["amount"] == round(sig["qty"] * sig["price"], 2)
    # Normal affordable amount path under the switch unchanged.
    params_norm = dict(params)
    params_norm["ladder_buy_amount"] = 20000.0
    params_norm["max_order_amount"] = 0.0
    sig2 = rules_nshape.rule_n_shape(params_norm, base_ctx())
    assert sig2 is not None and sig2["qty"] == 1700
    # qty>0 branch: amount=round(qty*price,2), not the 20000 ladder target.
    assert sig2["amount"] == round(1700 * 11.2, 2)
    assert sig2["amount"] != 20000.0


def test_min_one_lot_high_price_paths():
    """§3.4 high-price cases: legacy declines; switch on buys one lot unless capped.

    §NSHAPE-LIVE-D1：baked 默认已 live=1，这里显式置 0 锁住 legacy 分支。
    """
    params = baked_params()
    params["n_shape_min_one_lot"] = 0
    scale = 250.0 / 11.2

    def high_ctx(**over):
        bars = make_bars()
        for row in bars:
            for field in ("open", "high", "low", "close"):
                row[field] = row[field] * scale
        return base_ctx(last_price=250.0, day_open=11.22 * scale,
                        bars=bars, **over)

    # Switch off: 20000 / 250 = 80 shares < 1 lot -> legacy signal_unbuildable.
    ctx = high_ctx()
    assert rules_nshape.rule_n_shape(params, ctx) is None
    assert ctx.get("_n_shape_skip") == "signal_unbuildable"
    assert ctx.get("_n_shape_signal_fail") == "below_one_lot"
    # Switch on, no cap: exactly one lot at 250 -> qty=100, amount=25000.
    params_on = dict(params)
    params_on["n_shape_min_one_lot"] = 1
    params_on["max_order_amount"] = 0.0
    ctx1 = high_ctx()
    sig = rules_nshape.rule_n_shape(params_on, ctx1)
    assert sig is not None, ctx1.get("_n_shape_skip")
    assert sig["qty"] == 100
    assert sig["amount"] == 25000.0
    # Switch on, cap below one-lot cost: refuse with named readout.
    params_cap = dict(params_on)
    params_cap["max_order_amount"] = 20000.0
    ctx2 = high_ctx()
    assert rules_nshape.rule_n_shape(params_cap, ctx2) is None
    assert ctx2.get("_n_shape_skip") == "signal_below_one_lot_cap"
    assert ctx2.get("_n_shape_signal_fail") == "signal_below_one_lot_cap"
    assert ctx2["_n_shape_signal_fail_info"]["one_lot_cost"] == pytest.approx(25000.0)


def test_event_quant_ledger_keys_present():
    """All new NSHAPE-EVENT-QUANT keys are in the ledger and in baked params."""
    # 台账与烘参必须同时出现全部新增键，任一缺失即红。
    params = baked_params()
    want = [
        "n_shape_max_d1", "n_shape_d1_semantics", "n_shape_d1_zero_neutral",
        "n_shape_threshold_zero", "n_shape_d1_calibration",
        "n_shape_d1_calib_base", "n_shape_d1_calib_slope",
        "n_shape_d4_macd_enabled", "n_shape_macd_fast", "n_shape_macd_slow",
        "n_shape_macd_signal", "n_shape_macd_window_bars",
        "n_shape_macd_min_bars", "n_shape_macd_cache_ttl_sec",
        "n_shape_macd_max_codes_per_round", "n_shape_macd_fetch_count",
        "n_shape_macd_prev_day_seed", "n_shape_macd_insufficient_ttl_sec",
        "n_shape_min_one_lot", "n_shape_confirm_observe_early",
        "n_shape_rank_enabled", "n_shape_rank_min_pct",
        "n_shape_rank_min_candidates", "vwap_pullback_pct_n_shape",
        "max_signal_vwap_premium_pct_n_shape",
    ]
    declared = set(rules_nshape.N_SHAPE_PARAM_KEYS)
    for key in want:
        assert key in declared, key
        assert key in params, key
    # §NSHAPE-LIVE-D1（2026-12-26）：5 键直接 live 的烘参值锚（其余开关保持关闭）
    assert params["n_shape_d1_semantics"] == 1
    assert params["n_shape_d1_zero_neutral"] == 1
    assert params["n_shape_threshold_zero"] == 50
    assert params["n_shape_d4_macd_enabled"] == 1
    assert params["n_shape_min_one_lot"] == 1
    assert params["n_shape_d1_calibration"] == 0
    assert params["n_shape_rank_enabled"] == 0
    assert params["n_shape_crowd_enabled"] == 0
    assert params["n_shape_confirm_observe_early"] == 0
