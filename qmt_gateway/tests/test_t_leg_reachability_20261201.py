#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""2026-12-01 SELL-LEG-GUARD D-3: T-leg reachability locks.

The box never did a T because a held code outside `params.symbols` had no
baked `float_shares`; the liquidity gate then refused it with a reason that
looked like "upstream has no value". These tests pin the two conservative
fixes: distinguish "not baked" from "no value", and tier the two basis gates
on the same float-cap ruler as the turnover gate (unreadable cap = strictest).
"""

import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GW_DIR = os.path.dirname(HERE)
sys.path.insert(0, GW_DIR)

import rules_t as rt  # noqa: E402
from test_rules_t import BASE_PARAMS  # noqa: E402

TIERS = [
    {"min_cap_yi": 500, "pct": 0.5},
    {"min_cap_yi": 100, "pct": 0.6},
    {"min_cap_yi": 0, "pct": 0.8},
]


class TestFloatCapTiers(unittest.TestCase):
    def test_big_cap_gets_looser_vwap_gate(self):
        p = dict(BASE_PARAMS, t_vwap_dev_tiers=TIERS)
        self.assertEqual(rt._tiered_gate_of(p, {"float_mcap_yi": 600.0},
                                            "t_vwap_dev_pct", "t_vwap_dev_tiers"),
                         (0.5, "tier"))

    def test_mid_cap(self):
        p = dict(BASE_PARAMS, t_vwap_dev_tiers=TIERS)
        self.assertEqual(rt._tiered_gate_of(p, {"float_mcap_yi": 200.0},
                                            "t_vwap_dev_pct", "t_vwap_dev_tiers"),
                         (0.6, "tier"))

    def test_reading_missing_uses_strictest_flat_value(self):
        p = dict(BASE_PARAMS, t_vwap_dev_tiers=TIERS)
        self.assertEqual(rt._tiered_gate_of(p, {"float_mcap_yi": None},
                                            "t_vwap_dev_pct", "t_vwap_dev_tiers"),
                         (p["t_vwap_dev_pct"], "flat_no_mcap"))

    def test_empty_tier_table_keeps_flat_behaviour(self):
        p = dict(BASE_PARAMS, t_vwap_dev_tiers=[])
        self.assertEqual(rt._tiered_gate_of(p, {"float_mcap_yi": 600.0},
                                            "t_vwap_dev_pct", "t_vwap_dev_tiers"),
                         (p["t_vwap_dev_pct"], "flat"))


class TestTurnoverReasonSplit(unittest.TestCase):
    def _params(self):
        p = dict(BASE_PARAMS)
        p.update({"t_min_amount_wan": 0.0, "t_min_turnover_pct": 1.5,
                  "t_min_turnover_tiers": [], "t_st_markers": [],
                  "t_min_listed_days": 0, "t_listed_days_auto": False})
        return p

    def test_no_precalc_reason_is_named(self):
        blocked, reason = rt.t_liquidity_gate(
            self._params(), {"turnover_pct": None, "amount": 1e7,
                             "name": "测试", "_turnover_no_precalc": True})
        self.assertTrue(blocked)
        self.assertIn("turnover_no_precalc", reason)

    def test_baked_but_unreadable_keeps_old_reason(self):
        blocked, reason = rt.t_liquidity_gate(
            self._params(), {"turnover_pct": None, "amount": 1e7,
                             "name": "测试", "_turnover_no_precalc": False})
        self.assertTrue(blocked)
        self.assertIn("turnover_unavailable", reason)


if __name__ == "__main__":
    unittest.main()
