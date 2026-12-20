#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Rule-matrix default-off and legacy-boundary locks (2026-12-20, B-06).

Pure ASCII by carrier discipline. No IO into production data; only baked PARAMS
and pure rule helpers are exercised. These tests pin the facts that the new
institutional knobs stay off by default, that P0 profit/stop protections keep
their documented defaults, that legacy_position_codes is a runtime-only key,
and that legacy-bound positions keep the old ladder.
"""

import json
import os
import sys
import unittest
from pathlib import Path

HERE = Path(__file__).resolve()
ROOT = HERE.parents[2]
GW = ROOT / "qmt_gateway"
sys.path.insert(0, str(GW))

import local_executor as lex  # noqa: E402


def P(**overrides):
    """Return a copy of baked PARAMS with test overrides applied."""
    out = dict(lex.PARAMS)
    out.update(overrides)
    return out


def C(**overrides):
    """Build a minimal decision context with stable neutral defaults."""
    base = {
        "symbol": "600000.SH",
        "hhmm": "10:15",
        "now_ts": 1700000000,
        "news_event_score": 0,
        "last_price": 9.0,
        "prev_close": 10.0,
        "day_high": 10.2,
        "day_low": 9.0,
        "volume_ratio": 1.0,
        "flow_today_pct": 0.0,
        "sector_state": "neutral",
        "trend_stock": "flat",
        "vwap_dev": 0.0,
    }
    base.update(overrides)
    return base


class StaticDefaults(unittest.TestCase):
    """Pin default-off institutional knobs and documented P0 defaults."""

    def test_institutional_knobs_default_off(self):
        off_keys = [
            "add_pyramid_enabled", "tp_trail_atr_enabled", "t_leg_stop_enabled",
            "t_spread_vol_enabled", "red_block_new_buy", "holiday_block_new",
            "remark_probe_enabled",
        ]
        zero_keys = [
            "add_pyramid_arm_pct", "add_pyramid_max_times", "add_pyramid_size_pct",
            "t_leg_stop_pct", "t_spread_vol_mult", "t_spread_vol_max_pct",
            "tp_trail_atr_arm_pct", "tp_trail_atr_bars", "tp_trail_atr_mult",
            "tp_trail_atr_floor_pct", "n_shape_chase_max_pct", "n_shape_block_cold",
            "n_shape_block_overdrawn", "n_shape_morph_gate",
        ]
        for key in off_keys:
            self.assertFalse(lex.PARAMS[key], key)
        for key in zero_keys:
            self.assertEqual(lex.PARAMS[key], 0, key)

    def test_p0_defaults_are_documented(self):
        self.assertTrue(lex.PARAMS["tp_profit_protect_enabled"])
        self.assertTrue(lex.PARAMS["stop_loss_adaptive_enabled"])
        self.assertTrue(lex.PARAMS["stop_loss_probe_guard_enabled"])
        self.assertEqual(float(lex.PARAMS["tp_profit_giveback_frac_pct"]), 35.0)
        self.assertEqual(float(lex.PARAMS["tp_profit_giveback_cap_pp"]), 3.0)
        self.assertEqual(float(lex.PARAMS["tp_profit_lock_pp"]), 1.5)
        self.assertEqual(lex.PARAMS["stop_loss_probe_open_windows"], [["09:30", "09:45"]])

    def test_production_rule_arm(self):
        arm = lex.PARAMS["rule_arm"]
        self.assertEqual(arm["double_bump"], "off")
        self.assertEqual(arm["dragon_return"], "off")
        self.assertEqual(arm["n_shape"], "live")
        self.assertEqual(arm["dragon"], "live")


class LegacyBoundary(unittest.TestCase):
    def test_runtime_keys_not_in_static_files(self):
        params = json.loads((GW / "local_executor_params.json").read_text(encoding="utf-8"))
        blob = json.dumps(params)
        for key in ("legacy_position_codes", "sell_obs_snapshot", "t_anchor_book"):
            self.assertNotIn('"' + key + '"', blob)
        knobs = (ROOT / "internal" / "config" / "carrier_knobs.go").read_text(encoding="utf-8")
        for key in ("legacy_position_codes", "sell_obs_snapshot", "t_anchor_book"):
            self.assertNotIn(key, knobs)

    def test_legacy_position_keeps_old_ladder(self):
        ctx = C()
        base = lex._shifted_lines(P(), ctx)
        legacy = P(legacy_position_codes=["600000.SH"])
        self.assertTrue(lex._legacy_position(legacy, ctx))
        self.assertFalse(lex._legacy_position(P(), ctx))
        lines = lex._stop_loss_lines(legacy, ctx)
        self.assertEqual(lines["sl_ratio"], base["sl_ratio"])
        self.assertEqual(lines["reduce_ratio"], base["reduce_ratio"])
        self.assertIsNone(lex._tp_profit_protect_line(legacy, ctx, 10.0, 5.0, 2.0))


class DefaultOffEquivalence(unittest.TestCase):
    def test_stop_adaptive_off_matches_shifted_lines(self):
        ctx = C()
        base = lex._shifted_lines(P(), ctx)
        lines = lex._stop_loss_lines(P(stop_loss_adaptive_enabled=False), ctx)
        self.assertEqual(lines["sl_ratio"], base["sl_ratio"])
        self.assertEqual(lines["reduce_ratio"], base["reduce_ratio"])
        self.assertEqual(lines["buffer_pp"], 0.0)
        self.assertFalse(lines["stress"])

    def test_stop_adaptive_widens_without_stress(self):
        ctx = C()
        base = lex._shifted_lines(P(), ctx)
        lines = lex._stop_loss_lines(P(), ctx)
        self.assertLess(lines["sl_ratio"], base["sl_ratio"])
        self.assertLess(lines["reduce_ratio"], base["reduce_ratio"])
        self.assertGreater(lines["buffer_pp"], 0.0)
        self.assertLessEqual(lines["buffer_pp"], 1.5)

    def test_stress_cancels_widening(self):
        ctx = C(volume_ratio=3.0, last_price=9.8, prev_close=10.0,
                flow_today_pct=-2.0, sector_state="retreat")
        lines = lex._stop_loss_lines(P(), ctx)
        self.assertTrue(lines["stress"])
        self.assertEqual(lines["buffer_pp"], 0.0)

    def test_profit_protect_off_returns_none(self):
        ctx = C()
        self.assertIsNone(lex._tp_profit_protect_line(
            P(tp_profit_protect_enabled=False), ctx, 10.0, 5.0, 2.0))
        self.assertIsNotNone(lex._tp_profit_protect_line(P(), ctx, 10.0, 5.0, 2.0))

    def test_no_secret_in_test_fixture(self):
        # Guard against accidentally pasting real credentials into the fixture.
        blob = json.dumps(P())
        self.assertNotIn("Bearer ", blob)
        self.assertNotIn("password", blob.lower())


if __name__ == "__main__":
    unittest.main()
