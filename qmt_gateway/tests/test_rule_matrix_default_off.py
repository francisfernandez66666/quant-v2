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

    # P0 defaults plus the two monotonic and five exec-price keys.
    def test_p0_defaults_are_documented(self):
        self.assertTrue(lex.PARAMS["tp_profit_protect_enabled"])
        self.assertTrue(lex.PARAMS["stop_loss_adaptive_enabled"])
        self.assertTrue(lex.PARAMS["stop_loss_probe_guard_enabled"])
        self.assertEqual(float(lex.PARAMS["tp_profit_giveback_frac_pct"]), 35.0)
        self.assertEqual(float(lex.PARAMS["tp_profit_giveback_cap_pp"]), 3.0)
        self.assertEqual(float(lex.PARAMS["tp_profit_lock_pp"]), 1.5)
        # 2026-12-30 D1: profit-protect / lock-profit arm threshold defaults 5.0; legacy 3.0 stays.
        self.assertEqual(float(lex.PARAMS["tp_profit_protect_arm_pct"]), 5.0)
        self.assertEqual(float(lex.PARAMS["tp_peak_arm_pct"]), 3.0)
        # 2026-12-30 D4: kind whitelist for ported full-sell downgrade to half.
        self.assertEqual(lex.PARAMS["port_sell_half_kinds"], ["high_churn"])
        # 2026-12-30 D6: 10-minute confirm windows on both TP legs; generic 15 unchanged.
        self.assertEqual(float(lex.PARAMS["sell_confirm_window_min_take_profit"]), 10.0)
        self.assertEqual(float(lex.PARAMS["sell_confirm_window_min_take_profit_clear"]), 10.0)
        self.assertEqual(float(lex.PARAMS["sell_confirm_window_min"]), 15.0)
        self.assertEqual(lex.PARAMS["stop_loss_probe_open_windows"], [["09:30", "09:45"]])
        self.assertTrue(lex.PARAMS["sell_confirm_monotonic_enabled"])
        self.assertTrue(lex.PARAMS["buy_confirm_monotonic_enabled"])
        self.assertFalse(lex.PARAMS["exec_price_policy_enabled"])
        self.assertEqual(float(lex.PARAMS["exec_price_max_slip_bps"]), 100.0)
        self.assertEqual(float(lex.PARAMS["exec_price_max_spread_pct"]), 1.0)
        self.assertEqual(float(lex.PARAMS["exec_price_flash_dev_pct"]), 3.0)
        self.assertEqual(float(lex.PARAMS["exec_price_flash_window_sec"]), 60.0)

    # Verify all 28 institutional knobs default off/zero.
    def test_all_28_institutional_knobs_default_off(self):
        expected = {
            "stop_breakeven_enabled": False, "stop_breakeven_arm_pct": 0,
            "stop_breakeven_extra_pp": 0, "tp_trail_atr_enabled": False,
            "tp_trail_atr_bars": 0, "tp_trail_atr_mult": 0,
            "tp_trail_atr_floor_pct": 0, "tp_trail_atr_arm_pct": 0,
            "tp_blowoff_enabled": False, "tp_blowoff_vol_ratio": 0,
            "tp_blowoff_retr_pct": 0, "tp_blowoff_min_profit_pct": 0,
            "add_pyramid_enabled": False, "add_pyramid_arm_pct": 0,
            "add_pyramid_max_times": 0, "add_pyramid_size_pct": 0,
            "add_loss_guard_enabled": False, "add_loss_guard_loss_pct": 0,
            "reduce_vol_enabled": False, "reduce_vol_bars": 0,
            "reduce_vol_mult": 0, "reduce_vol_floor_pp": 0,
            "reduce_vol_cap_pp": 0, "t_leg_stop_enabled": False,
            "t_leg_stop_pct": 0, "t_spread_vol_enabled": False,
            "t_spread_vol_mult": 0, "t_spread_vol_max_pct": 0,
        }
        self.assertEqual(len(expected), 28)
        for key, want in expected.items():
            self.assertIn(key, lex.PARAMS, key)
            self.assertEqual(lex.PARAMS[key], want, key)

    # Verify P0 take-profit/stop keys match documented defaults.
    def test_all_p0_keys_documented(self):
        self.assertTrue(lex.PARAMS["tp_profit_protect_enabled"])
        self.assertEqual(float(lex.PARAMS["tp_profit_giveback_frac_pct"]), 35.0)
        self.assertEqual(float(lex.PARAMS["tp_profit_giveback_cap_pp"]), 3.0)
        self.assertEqual(float(lex.PARAMS["tp_profit_lock_pp"]), 1.5)
        self.assertTrue(lex.PARAMS["stop_loss_adaptive_enabled"])
        self.assertEqual(float(lex.PARAMS["stop_loss_adaptive_atr_mult"]), 0.5)
        self.assertEqual(lex.PARAMS["stop_loss_adaptive_atr_bars"], 5)
        self.assertEqual(float(lex.PARAMS["stop_loss_adaptive_cap_pp"]), 1.5)
        self.assertEqual(lex.PARAMS["stop_loss_stress_min_signals"], 2)
        self.assertEqual(float(lex.PARAMS["stop_loss_stress_vol_ratio"]), 2.0)
        self.assertEqual(float(lex.PARAMS["stop_loss_stress_day_pct"]), -1.0)
        self.assertEqual(float(lex.PARAMS["stop_loss_stress_flow_pct"]), -1.0)
        self.assertEqual(float(lex.PARAMS["stop_loss_stress_vwap_pct"]), -1.0)
        self.assertTrue(lex.PARAMS["stop_loss_probe_guard_enabled"])

    def test_fuyao_knobs_default_off(self):
        """FUYAO-SANDBOX 2026-12-25 (batches A/B/C): 17 static keys; FUYAO-LLM-WIRING phase 1 approved 2 keys,
        and FUYAO-STAGE3-BANDS (2026-12-27) additionally approved fuyao_fin_enabled=true (3 approved keys total);
        all other unapproved fuyao knobs remain off/0/empty."""
        # FUYAO-STAGE3-BANDS (stage 3): fin bands + switch approved (8 fin keys shadow-only);
        # all other unapproved fuyao knobs remain off/0/empty.
        approved_on = {"fuyao_news_risk_enabled": True,
                       "fuyao_news_risk_min_abs_score": 0.7,
                       "fuyao_fin_enabled": True}
        off_keys = [
            "fuyao_meta_enabled", "fuyao_buckets_enabled",
            "fuyao_news_enabled",
            "fuyao_limit_stats_enabled", "fuyao_hotlist_enabled",
        ]
        zero_keys = [
            "fuyao_meta_max_age_days", "fuyao_buckets_max_age_days",
            "fuyao_buckets_min_coverage_pct", "fuyao_news_max_age_days",
            "fuyao_hotlist_max_age_days",
        ]
        empty_maps = [
            "fuyao_news_bands",
            "fuyao_limit_stats_bands", "fuyao_hotlist_bands",
        ]
        for key in off_keys:
            self.assertIs(lex.PARAMS[key], False, key)
        for key in zero_keys:
            self.assertEqual(lex.PARAMS[key], 0, key)
        for key in empty_maps:
            self.assertEqual(lex.PARAMS[key], {}, key)
        self.assertEqual(sorted(lex.PARAMS["fuyao_fin_bands"].keys()), sorted(["RDRatio", "FCF", "FCFYield", "Accruals", "DebtRatioQ", "EquityMultiplier", "GrossMarginQ", "NetMarginQ"]))
        for key, want in approved_on.items():
            self.assertEqual(lex.PARAMS[key], want, key)

    def test_production_rule_arm(self):
        arm = lex.PARAMS["rule_arm"]
        self.assertEqual(arm["double_bump"], "live")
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

    def test_legacy_position_removed_and_params_ignored(self):
        """Negative lock: legacy helpers are gone and stale params do nothing."""
        self.assertFalse(hasattr(lex, "_legacy_position"))
        self.assertFalse(hasattr(lex, "_legacy_bare"))
        src = (GW / "local_executor.py").read_text(encoding="utf-8")
        self.assertNotIn("_legacy_position", src)
        self.assertNotIn("_legacy_bare", src)
        self.assertNotIn("legacy_position_codes", src)
        strat_src = (GW / "qmt_internal_strategy.py").read_text(encoding="utf-8")
        self.assertNotIn("_legacy_position", strat_src)
        self.assertNotIn("_legacy_bare", strat_src)
        self.assertNotIn("legacy_position_codes", strat_src)
        hr_src = (ROOT / "scripts" / "carrier_hot_reload_gz.py").read_text(encoding="utf-8")
        self.assertNotIn("legacy_position_codes", hr_src)
        ctx = C()
        stale = P(legacy_position_codes=["600000.SH"])
        clean = P()
        self.assertEqual(lex._stop_loss_lines(stale, ctx),
                         lex._stop_loss_lines(clean, ctx))
        self.assertEqual(
            lex._tp_profit_protect_line(stale, ctx, 10.0, 5.0, 2.0),
            lex._tp_profit_protect_line(clean, ctx, 10.0, 5.0, 2.0))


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
        self.assertIsNotNone(lex._tp_profit_protect_line(P(), ctx, 10.0, 6.0, 2.0))

    def test_no_secret_in_test_fixture(self):
        # Guard against accidentally pasting real credentials into the fixture.
        blob = json.dumps(P())
        self.assertNotIn("Bearer ", blob)
        self.assertNotIn("password", blob.lower())


class CombinationInvariants(unittest.TestCase):
    """Pairwise/single-knob combinations: disabled knobs never change old behavior."""

    def _helpers_off_equal(self, overrides):
        ctx = C()
        base = P(**overrides)
        off = dict(overrides)
        off["stop_breakeven_enabled"] = False
        off["tp_trail_atr_enabled"] = False
        off["tp_blowoff_enabled"] = False
        off["reduce_vol_enabled"] = False
        off["tp_profit_protect_enabled"] = False
        off["stop_loss_adaptive_enabled"] = False
        off["stop_loss_probe_guard_enabled"] = False
        all_off = P(**off)
        self.assertEqual(lex._stop_loss_lines(base, ctx), lex._stop_loss_lines(all_off, ctx))
        self.assertEqual(
            lex._tp_profit_protect_line(base, ctx, 10.0, 8.0, 6.0),
            lex._tp_profit_protect_line(all_off, ctx, 10.0, 8.0, 6.0),
        )
        self.assertEqual(
            lex._tp_trail_band(base, ctx, 10.0, 11.0, 3.0),
            lex._tp_trail_band(all_off, ctx, 10.0, 11.0, 3.0),
        )
        self.assertEqual(
            lex._tp_blowoff_line(base, ctx, 11.0, 10.0, 8.0),
            lex._tp_blowoff_line(all_off, ctx, 11.0, 10.0, 8.0),
        )

    # Enabling a single institutional knob must not change the old stop ladder.
    def test_single_institutional_knob_off_keeps_old_ladder(self):
        ctx = C()
        base = lex._stop_loss_lines(P(), ctx)
        single_on = [
            {"stop_breakeven_enabled": True, "stop_breakeven_arm_pct": 2.0,
             "stop_breakeven_extra_pp": 0.5},
            {"tp_trail_atr_enabled": True, "tp_trail_atr_bars": 5,
             "tp_trail_atr_mult": 0.5, "tp_trail_atr_floor_pct": 1.0,
             "tp_trail_atr_arm_pct": 2.0},
            {"tp_blowoff_enabled": True, "tp_blowoff_vol_ratio": 2.0,
             "tp_blowoff_retr_pct": 1.0, "tp_blowoff_min_profit_pct": 1.0},
            {"add_pyramid_enabled": True, "add_pyramid_arm_pct": 2.0,
             "add_pyramid_max_times": 1, "add_pyramid_size_pct": 10.0},
            {"add_loss_guard_enabled": True, "add_loss_guard_loss_pct": -1.0},
            {"reduce_vol_enabled": True, "reduce_vol_bars": 5,
             "reduce_vol_mult": 0.5, "reduce_vol_floor_pp": 0.5,
             "reduce_vol_cap_pp": 1.5},
            {"t_leg_stop_enabled": True, "t_leg_stop_pct": 1.0},
            {"t_spread_vol_enabled": True, "t_spread_vol_mult": 0.5,
             "t_spread_vol_max_pct": 1.0},
        ]
        for overrides in single_on:
            lines = lex._stop_loss_lines(P(**overrides), ctx)
            self.assertEqual(lines["sl_ratio"], base["sl_ratio"], overrides)
            self.assertEqual(lines["reduce_ratio"], base["reduce_ratio"], overrides)

    # Enabling pairwise combinations must not crash, and legacy positions keep the old ladder.
    def test_pairwise_enabled_combinations_do_not_crash_and_legacy_wins(self):
        ctx = C(tp_peak=11.0, tp_pnl_pct=8.0, atr_pct=2.0,
                volume_ratio=3.0, last_price=9.0)
        combos = [
            {"stop_breakeven_enabled": True, "stop_breakeven_arm_pct": 2.0,
             "stop_breakeven_extra_pp": 0.5, "tp_trail_atr_enabled": True,
             "tp_trail_atr_bars": 5, "tp_trail_atr_mult": 0.5,
             "tp_trail_atr_floor_pct": 1.0, "tp_trail_atr_arm_pct": 2.0},
            {"tp_blowoff_enabled": True, "tp_blowoff_vol_ratio": 2.0,
             "tp_blowoff_retr_pct": 1.0, "tp_blowoff_min_profit_pct": 1.0,
             "reduce_vol_enabled": True, "reduce_vol_bars": 5,
             "reduce_vol_mult": 0.5, "reduce_vol_floor_pp": 0.5,
             "reduce_vol_cap_pp": 1.5},
            {"add_pyramid_enabled": True, "add_pyramid_arm_pct": 2.0,
             "add_pyramid_max_times": 1, "add_pyramid_size_pct": 10.0,
             "add_loss_guard_enabled": True, "add_loss_guard_loss_pct": -1.0,
             "t_leg_stop_enabled": True, "t_leg_stop_pct": 1.0,
             "t_spread_vol_enabled": True, "t_spread_vol_mult": 0.5,
             "t_spread_vol_max_pct": 1.0},
        ]
        old_base = lex._shifted_lines(P(), ctx)
        for overrides in combos:
            p = P(**overrides)
            lines = lex._stop_loss_lines(p, ctx)
            self.assertLessEqual(lines["sl_ratio"], 1.0, overrides)
            self.assertLessEqual(lines["reduce_ratio"], 1.0, overrides)
            # legacy_position_codes is ignored uniformly by all rules.
            stale = P(**dict(overrides, legacy_position_codes=["600000.SH"]))
            ll = lex._stop_loss_lines(stale, ctx)
            self.assertEqual(ll, lines, overrides)
            self.assertEqual(
                lex._tp_profit_protect_line(stale, ctx, 10.0, 8.0, 6.0),
                lex._tp_profit_protect_line(p, ctx, 10.0, 8.0, 6.0), overrides)
            self.assertEqual(
                lex._tp_blowoff_line(stale, ctx, 11.0, 10.0, 8.0),
                lex._tp_blowoff_line(p, ctx, 11.0, 10.0, 8.0), overrides)

    def test_runtime_keys_absent_from_baked_params(self):
        for key in ("legacy_position_codes", "sell_obs_snapshot", "t_anchor_book",
                    "fuyao_buckets_day"):
            self.assertNotIn(key, lex.PARAMS)

    def test_protocol_matrix_doc_exists_and_lists_28_knobs(self):
        doc = (ROOT / "docs" / "PROTOCOL_RULES_MATRIX_20261220.md")
        if not doc.is_file():
            return  # docs is a git-ignored directory; gate checks it separately
        text = doc.read_text(encoding="utf-8")
        for key in ("stop_breakeven_enabled", "tp_blowoff_enabled",
                    "add_pyramid_enabled", "add_loss_guard_enabled",
                    "reduce_vol_enabled", "t_leg_stop_enabled",
                    "t_spread_vol_enabled", "legacy_position_codes"):
            self.assertIn(key, text)


if __name__ == "__main__":
    unittest.main()
