#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""2026-12-01 SELL-LEG-GUARD: carrier-side line-shift regression locks.

The Go side has its own ten-case `sell_line_shift_20261201_test.go`. This file
pins the Python mirror: with no signal every line is the baked value, a long
signal widens the exits, a bearish one tightens them, the clear line moves by
at most one point, and the ladder can never collapse onto one price.
"""

import os
import sys
import unittest

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
sys.path.insert(0, GW_DIR)

import local_executor as lex  # noqa: E402


def P(**overrides):
    out = dict(lex.PARAMS)
    out.update(overrides)
    return out


def C(**overrides):
    """夹具：构造一份完整的规则层 ctx（代码/日期/价/成本/持仓，缺省是主板 600000）。"""
    base = {
        "symbol": "600000.SH",
        "day": "20261201",
        "trading_day": True,
        "last_price": 10.0,
        "position_cost": 10.0,
        "position_qty": 1000,
        "now_ts": 1000.0,
        "_sell_bear_hit": False,
        "_sell_bull_active": False,
        "_sell_bull_at": None,
        "news_event_score": None,
        "tp_known": False,
        "tp_pct": None,
        "tp_peak": None,
        "tp_stage": 0,
        "tp_manual": False,
        "tp_dragon_open_no_reseal": False,
    }
    base.update(overrides)
    return base


class TestShiftedLines(unittest.TestCase):
    def test_no_signal_returns_baked_values_untouched(self):
        p, c = P(), C()
        lines = lex._shifted_lines(p, c)
        self.assertEqual(lines["dir"], p["sig_shift_dir_none"])
        self.assertIs(lines["sl_ratio"], p["stop_loss_ratio"])
        self.assertIs(lines["reduce_ratio"], p["reduce_position_ratio"])
        self.assertEqual(lines["half_retr"], p["tp_trail_half_retr_pct"])
        self.assertEqual(lines["clear_retr"], p["tp_trail_clear_retr_pct"])
        self.assertFalse(lines["capped"])
        self.assertFalse(lines["reduced"])

    def test_long_widens_all_four_lines(self):
        lines = lex._shifted_lines(P(), C(_sell_bull_active=True, _sell_bull_at=1000.0))
        self.assertEqual(lines["dir"], P()["sig_shift_dir_long"])
        self.assertAlmostEqual(lines["sl_ratio"], 0.92)       # -7 -> -8
        self.assertAlmostEqual(lines["reduce_ratio"], 0.95)   # -4 -> -5
        self.assertAlmostEqual(lines["half_retr"], 5.0)       # 4 -> 5
        self.assertAlmostEqual(lines["clear_retr"], 8.0)      # 7 -> 8

    def test_bear_tightens_all_four_lines(self):
        lines = lex._shifted_lines(P(), C(_sell_bear_hit=True))
        self.assertEqual(lines["dir"], P()["sig_shift_dir_short"])
        self.assertAlmostEqual(lines["sl_ratio"], 0.94)       # -7 -> -6
        self.assertAlmostEqual(lines["reduce_ratio"], 0.97)   # -4 -> -3
        self.assertAlmostEqual(lines["half_retr"], 3.0)
        self.assertAlmostEqual(lines["clear_retr"], 6.0)

    def test_bear_outranks_bull(self):
        lines = lex._shifted_lines(P(), C(_sell_bull_active=True, _sell_bull_at=1000.0,
                                          _sell_bear_hit=True))
        self.assertEqual(lines["dir"], P()["sig_shift_dir_short"])

    def test_stale_bull_is_ignored(self):
        lines = lex._shifted_lines(P(), C(_sell_bull_active=True, _sell_bull_at=100.0,
                                          now_ts=1000.0))
        self.assertEqual(lines["dir"], P()["sig_shift_dir_none"])

    def test_clear_line_cap_is_one_point_even_with_a_large_delta(self):
        p = P(sig_shift_sl_pts=9, sig_shift_max_pts=9)
        lines = lex._shifted_lines(p, C(_sell_bull_active=True, _sell_bull_at=1000.0))
        self.assertAlmostEqual(lines["sl_ratio"], 0.92)
        self.assertTrue(lines["capped"])

    def test_reduce_never_reaches_clear_line(self):
        p = P(sig_shift_reduce_pts=9, sig_shift_sl_pts=0, sig_shift_max_pts=9)
        lines = lex._shifted_lines(p, C(_sell_bull_active=True, _sell_bull_at=1000.0))
        self.assertTrue(lines["reduced"])
        self.assertGreater(lines["reduce_ratio"], lines["sl_ratio"])  # trim above clear

    def test_point_rulers_follow_tp_delta(self):
        p = P()
        lines = lex._shifted_lines(p, C(tp_pct=15, _sell_bull_active=True,
                                        _sell_bull_at=1000.0))
        self.assertEqual(lines["tp_pct"], 18)
        self.assertEqual(lines["tp_giveback_pp"], p["tp_giveback_pp"] + 3)


class TestSellLegsReadShiftedLines(unittest.TestCase):
    def test_stop_loss_uses_shifted_clear_line(self):
        c = C(last_price=9.25, _sell_bull_active=True, _sell_bull_at=1000.0)
        self.assertIsNone(lex.rule_stop_loss(P(), c))    # -7.5% is inside -8%
        c["last_price"] = 9.19
        self.assertIsNotNone(lex.rule_stop_loss(P(), c))

    def test_stop_loss_tightens_under_bear(self):
        c = C(last_price=9.45, _sell_bear_hit=True)      # -5.5% is inside -6%
        self.assertIsNone(lex.rule_stop_loss(P(), c))
        c["last_price"] = 9.40                           # -6% now hits (base is -7%)
        self.assertIsNotNone(lex.rule_stop_loss(P(), c))

    def test_reduce_trims_under_long_signal(self):
        c = C(last_price=9.50, _sell_bull_active=True, _sell_bull_at=1000.0)
        hit = lex.rule_reduce_position(P(), c)
        self.assertIsNotNone(hit)                         # -5% trim, no bull override
        self.assertEqual(hit["qty"], 500)

    def test_take_profit_target_uses_shifted_target(self):
        c = C(tp_known=True, tp_pct=15, tp_peak=12.0, last_price=11.0,
              tp_stage=0, tp_manual=False,
              _sell_bull_active=True, _sell_bull_at=1000.0)
        # 隔离 §359 profit-protect：本用例只锁多头部移位后的止盈目标。
        p = P(tp_profit_protect_enabled=False)
        c["position_cost"] = 10.0
        self.assertIsNone(lex.rule_take_profit(p, c))     # +10% < shifted +18
        c["last_price"] = 11.9
        self.assertIsNotNone(lex.rule_take_profit(p, c))  # +19%


if __name__ == "__main__":
    unittest.main()
