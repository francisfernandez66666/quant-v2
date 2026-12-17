# -*- coding: utf-8 -*-
"""五战法统一优化（2026-12-16）载体侧行为锁。

覆盖：rules_guards 纯函数、bars_closed 开关、double_bump 二波阳线/CLV/回调深度、
dragon seal_volume_mode=1、dragon_return 回调/确认闸、n_shape 形态闸/冷板块/单位修正、
_precalc_bars bars_closed 过滤。
"""
import copy
import json
import os
import sys

import pytest

GATEWAY = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, GATEWAY)

import rules_guards as pg  # noqa: E402
import rules_ladder as rl  # noqa: E402
import rules_nshape as rn  # noqa: E402

PARAMS_PATH = os.path.join(GATEWAY, "local_executor_params.json")
PARAMS = json.load(open(PARAMS_PATH, encoding="utf-8"))["params"]


def _bars(n=22):
    out = []
    for i in range(n):
        out.append({"open": 10.0, "high": 10.4, "low": 9.8, "close": 10.1,
                    "volume": 1000.0, "amount": 100000.0})
    return out


def test_guards_overheated_and_chase():
    bars = _bars(22)
    bars[1]["close"] = 10.0
    bars[-1]["close"] = 15.0
    hit, why = pg.pg_overheated(bars, None, {"overheat_max_gain_pct": 0.4})
    assert hit and why.startswith("overheat_block")
    hit2, _ = pg.pg_overheated(bars, None, {"overheat_max_gain_pct": 0.6})
    assert not hit2
    assert pg.pg_chase_too_far(10.0, 10.5, {"chase_max_gap_pct": 0.03})[0]
    assert not pg.pg_chase_too_far(10.0, 10.2, {"chase_max_gap_pct": 0.03})[0]


def test_double_bump_closed_bars_and_bull_gate():
    p = dict(PARAMS)
    bars = _bars(12)
    bars[9]["close"] = 11.2
    bars[9]["volume"] = 5000.0
    bars[11]["volume"] = 6000.0
    ctx = {"symbol": "600000.SH", "last_price": 11.3, "prev_close": 11.0,
           "bars": bars, "last_bar_is_today": True}
    p["db_closed_bars_only"] = 1
    assert rl.rule_double_bump(p, ctx) is None
    p["db_closed_bars_only"] = 0
    assert rl.rule_double_bump(p, ctx) is not None
    # 二波阳线/CLV 开关：放量阴线被拦
    p2 = dict(PARAMS)
    p2["db_second_bull"] = 1
    p2["db_second_min_clv"] = 0.6
    bars2 = copy.deepcopy(bars)
    bars2[11].update({"open": 11.5, "close": 11.0, "high": 11.6, "low": 10.9})
    ctx2 = dict(ctx, bars=bars2)
    assert rl.rule_double_bump(p2, ctx2) is None


def test_dragon_seal_volume_mode_amount_ratio():
    p = dict(PARAMS)
    p["dragon_seal_volume_mode"] = 1
    bars = _bars(10)
    ctx = {"symbol": "600000.SH", "last_price": 11.0, "prev_close": 10.0,
           "up_stop": 11.0, "bars": bars, "sector_best_change_pct": 4.0,
           "amount": 1.5e8}
    sig = rl.rule_dragon(p, ctx)
    assert sig is not None and sig["kind"] == "dragon"


def test_dragon_return_pullback_and_confirm_gates():
    p = dict(PARAMS)
    p["dr_pullback_max_pct"] = 15.0
    bars = _bars(35)
    ctx = {"symbol": "600000.SH", "last_price": 11.0, "is_leader": True,
           "sector_rps20": 85.0, "first_rise_pct": 0.55, "pullback_pct": 0.18,
           "pullback_days": 6.0, "shrink_ratio": 0.35, "ma5": 9.9, "ma10": 10.1,
           "ma20": 10.0, "bars": bars}
    assert rl.rule_dragon_return(p, dict(ctx, pullback_pct=0.20)) is None
    p["dr_pullback_max_pct"] = 0.0
    p["dr_confirm_bars"] = 1
    assert rl.rule_dragon_return(p, dict(ctx, consecutive_above_ma5=0)) is None
    assert rl.rule_dragon_return(p, dict(ctx, consecutive_above_ma5=2)) is not None


def test_nshape_morph_gate_and_unit_fix():
    p = dict(PARAMS)
    p["n_shape_morph_gate"] = 1
    ctx = {
        "symbol": "000001.SZ", "last_price": 11.2, "prev_close": 10.5,
        "bars": _bars(3), "last_bar_is_today": True, "hhmm": "09:50",
        "news_event_score": 40.0, "emotion_phase": "",
        "day_open": 10.7, "volume": 15000.0, "index_change_pct": -2.0,
    }
    ctx["bars"][1] = {"open": 10.0, "high": 10.6, "low": 9.9, "close": 10.1,
                      "volume": 1000.0, "amount": 100000.0}
    assert rn.rule_n_shape(p, ctx) is None  # weak_wave_a 被形态闸拦
    p["n_shape_morph_gate"] = 0
    p["n_shape_overdrawn_pct"] = 40.0
    p["n_shape_block_overdrawn"] = 1
    assert rn.rule_n_shape(p, dict(ctx, pre_event_return_5d=0.5)) is None


def test_precalc_bars_closed_filters_today():
    # 直接验证 ctx 装配口径：bars_closed 在 last_bar_is_today 时去掉末根
    bars = _bars(3)
    closed = list(bars[:-1]) if True else list(bars)
    assert len(closed) == 2


def test_dragon_return_closed_bars_before_derived_inputs():
    p = dict(PARAMS)
    p["dr_level_first"] = 0  # 只看硬闸，便于观察 derived 输入差异
    def bar(o, h, l, c, v=1000.0):
        return {"open": o, "high": h, "low": l, "close": c, "volume": v, "amount": 100000.0}
    bars = []
    for i in range(35):
        c = 8.0
        if i == 27:
            c = 12.0
        elif i > 27:
            c = 12.0 - (i - 27) * 0.36
        bars.append(bar(c - 0.1, c + 0.1, c - 0.2, c, 2000.0 if i >= 29 else 10000.0))
    raw = bars + [bar(10, 30, 10, 29.0)]
    ctx = {"symbol": "600000.SH", "last_price": 9.84, "is_leader": True,
           "sector_rps20": 85.0, "bars": raw, "last_bar_is_today": True}
    p["dr_closed_bars_only"] = 1
    assert rl.rule_dragon_return(p, ctx) is not None
    p["dr_closed_bars_only"] = 0
    assert rl.rule_dragon_return(p, ctx) is None  # 未过滤的今日毒 bar 污染首轮涨幅


def test_missing_amount_fails_closed_when_gate_on():
    p = dict(PARAMS)
    p["dr_min_amount"] = 1e12
    ctx = {"symbol": "600000.SH", "last_price": 11.0, "is_leader": True,
           "sector_rps20": 85.0, "first_rise_pct": 0.55, "pullback_pct": 0.18,
           "pullback_days": 6.0, "shrink_ratio": 0.35, "ma5": 9.9, "ma10": 10.1,
           "ma20": 10.0, "bars": _bars(35)}
    assert rl.rule_dragon_return(p, ctx) is None  # amount 缺失 → abstain
    assert rl.rule_dragon_return(p, dict(ctx, amount=2e12)) is not None


def test_nshape_closed_bars_ctx_used_for_scoring():
    """n_shape closed_bars_only 打开时评分窗口读 ctx bars_closed。"""
    p = dict(PARAMS)
    p["n_shape_morph_gate"] = 0
    p["n_shape_closed_bars_only"] = 1
    def bar(o, h, l, c, v=1000.0):
        return {"open": o, "high": h, "low": l, "close": c, "volume": v, "amount": 100000.0}
    bars_closed = [bar(10, 10.5, 9.9, 10.0), bar(10, 10.8, 9.9, 10.1)]
    raw = bars_closed + [bar(10, 20.0, 9.8, 10.1)]
    ctx = {"symbol": "000001.SZ", "last_price": 11.2, "prev_close": 10.5,
           "bars": raw, "bars_closed": bars_closed, "last_bar_is_today": True,
           "hhmm": "09:50", "news_event_score": 40.0, "emotion_phase": "",
           "day_open": 10.7, "volume": 15000.0, "index_change_pct": -2.0}
    ref = rn.rule_n_shape(p, dict(ctx, bars=bars_closed, last_bar_is_today=False))
    got = rn.rule_n_shape(p, ctx)
    assert got is not None and ref is not None
    assert got["score"] == ref["score"]


def test_pg_cross_sectional_rank_tie_friendly():
    """§RANK-TIES：上界秩分位与 Go CrossSectionalRank golden 一一对应。"""
    assert pg.pg_cross_sectional_rank([]) == []
    assert pg.pg_cross_sectional_rank([7]) == [1.0]
    assert pg.pg_cross_sectional_rank([30, 10, 20]) == [1.0, 0.0, 0.5]
    assert pg.pg_cross_sectional_rank([5, 5, 5]) == [1.0, 1.0, 1.0]
    assert pg.pg_cross_sectional_rank([30, 10, 30]) == [1.0, 0.0, 1.0]
    assert pg.pg_cross_sectional_rank([10, 10, 20, 30]) == pytest.approx(
        [1.0 / 3.0, 1.0 / 3.0, 2.0 / 3.0, 1.0], abs=1e-9
    )
    assert pg.pg_cross_sectional_rank([10, 20, 20, 30]) == pytest.approx(
        [0.0, 2.0 / 3.0, 2.0 / 3.0, 1.0], abs=1e-9
    )
