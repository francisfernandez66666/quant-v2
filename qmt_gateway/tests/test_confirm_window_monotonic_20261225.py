# test_confirm_window_monotonic_20261225.py -- CONFIRM-WINDOW-MONOTONIC behavior locks.
#
# Covers the monotonic sell risk window (reduce/stop_loss), sibling anchor/low
# inheritance, probe guard pass-through, shared monotonic buy confirmation,
# snapshot v2 encode/parse/restore, prune_0 and rollback tier. Pure ASCII.
import importlib.util
import io
import math
import os
import sys
import unittest
from contextlib import redirect_stdout
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, GATEWAY)

import local_executor as lex  # noqa: E402

_SRC_PATH = os.path.join(GATEWAY, "qmt_internal_strategy.py")
_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_monotonic_20261225", _SRC_PATH)
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)

BJ = timezone(timedelta(hours=8))
DAY = "20261225"
SYM = "300489.SZ"
T0 = 1000.0


def _source():
    with open(_SRC_PATH, encoding="utf-8") as fh:
        return fh.read()


# Reset strategy state to the isolated monotonic-window fixture.
def _state_reset():
    mod._STATE.clear()
    mod._STATE.update({
        "sent": set(), "buy_intents": set(), "buy_amounts": {},
        "buy_seen": {}, "buy_seen_day": "", "buy_seen_gen": {},
        "buy_scan_gen": 0, "buy_intent": {},
        "sell_obs": {}, "sell_obs_day": "", "sell_obs_restore_day": "",
        "sell_obs_snap_body": "", "sell_obs_snap_at": 0.0,
        "sell_obs_snap_emitted": False, "sell_lines": {},
        "warned": {}, "exec_mid_seen": {}, "basis": {}, "basis_day": "",
        "buy_tries": {}, "buy_tries_day": "", "open_buys": {},
        "open_buys_day": "", "t_sealed": {}, "t_sealed_day": "",
        "sell_obs_restore_fail_seen": set(), "sell_obs_counters": {},
        "tick_snapshot": {}, "tick_snapshot_round": None,
        "round_moment": None,
    })


# Base params with both monotonic switches enabled.
def _base_params(**overrides):
    p = {
        "sell_confirm_monotonic_enabled": True,
        "buy_confirm_monotonic_enabled": True,
        "sell_confirm_window_min": 15,
        "sell_confirm_window_min_stop_loss": 5,
        "sell_confirm_window_cap_min": 30,
        "sell_confirm_rebound_pct": 1.0,
        "sell_confirm_reset_buffer_pct": 0.5,
        "sell_confirm_close_reserve_min": 0,
        "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
        "sell_obs_restore_max_age_sec": 600,
        "buy_confirm_rounds": 2,
        "buy_confirm_min_gap_sec": 60,
        "buy_confirm_min_span_sec": 120,
        "buy_confirm_reset_sec": 300,
        # 2026-12-29 explicit rollback tier: legacy waterline/protective off.
        "protective_waterline_enabled": False,
        "protective_cost_freeze_enabled": False,
        "protective_fresh_recheck_enabled": False,
        "protective_held_fresh_tick_enabled": False,
    }
    p.update(overrides)
    return p


class MonotonicSellWindowTest(unittest.TestCase):
    def setUp(self):
        _STATE_SAVED = dict(mod._STATE)
        self._saved_state = _STATE_SAVED
        self._saved_params = dict(mod.PARAMS)
        _state_reset()
        mod.PARAMS.clear()
        mod.PARAMS.update(_base_params())

    def tearDown(self):
        mod._STATE.clear()
        mod._STATE.update(self._saved_state)
        mod.PARAMS.clear()
        mod.PARAMS.update(self._saved_params)

    def test_rebound_keeps_reduce_clock_and_confirms_at_15m(self):
        self.assertFalse(mod._confirm_sell(DAY, SYM, "reduce", T0, 9.0))
        key = (DAY, SYM, "reduce")
        e = mod._STATE["sell_obs"][key]
        self.assertEqual(e["since"], T0)
        self.assertEqual(e["first_hit_at"], T0)
        # +1.11% bounce at +3m marks rebound but keeps since/first_hit/rounds growing.
        self.assertFalse(mod._confirm_sell(DAY, SYM, "reduce", T0 + 180, 9.10))
        e = mod._STATE["sell_obs"][key]
        self.assertEqual(e["why"], "rebound")
        self.assertEqual(e["since"], T0)
        self.assertEqual(e["first_hit_at"], T0)
        self.assertEqual(e["rounds"], 2)
        self.assertEqual(e["rebounds"], 1)
        # Still pending one second before the 15m window; confirms at 15m.
        self.assertFalse(mod._confirm_sell(DAY, SYM, "reduce", T0 + 899, 9.10))
        self.assertEqual(mod._STATE["sell_obs"][key]["rounds"], 3)
        self.assertTrue(mod._confirm_sell(DAY, SYM, "reduce", T0 + 900, 9.10))
        self.assertEqual(mod._STATE["sell_obs"][key]["why"], "")

    def test_stop_loss_bounce_keeps_5m_window_and_cap_and_close_forced(self):
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0, 9.0))
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0 + 120, 9.10))
        e = mod._STATE["sell_obs"][(DAY, SYM, "stop_loss")]
        self.assertEqual(e["since"], T0)
        self.assertEqual(e["first_hit_at"], T0)
        self.assertEqual(e["why"], "rebound")
        self.assertTrue(mod._confirm_sell(DAY, SYM, "stop_loss", T0 + 300, 9.10))
        # Cap: a 45m stop window still fires by the 30m anti-spike ceiling.
        mod.PARAMS["sell_confirm_window_min_stop_loss"] = 45
        _state_reset()
        sym2 = "600721.SH"
        self.assertFalse(mod._confirm_sell(DAY, sym2, "stop_loss", T0, 9.0))
        fired_at = None
        for off in range(120, 1900, 60):
            if mod._confirm_sell(DAY, sym2, "stop_loss", T0 + off, 9.10):
                fired_at = T0 + off
                break
        self.assertIsNotNone(fired_at)
        self.assertGreaterEqual(fired_at, T0 + 1800)
        # close_forced: inside the closing 5m reserve the exit fires immediately.
        close_now = datetime(2026, 12, 25, 11, 27, 0, tzinfo=BJ).timestamp()
        mod.PARAMS["sell_confirm_close_reserve_min"] = 5
        self.assertTrue(mod._confirm_sell(DAY, "000001.SZ", "reduce", close_now, 9.0))

    def test_reduce_then_stop_loss_inherits_earlier_clock(self):
        self.assertFalse(mod._confirm_sell(DAY, SYM, "reduce", T0, 9.0))
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0 + 240, 8.95))
        st = mod._STATE["sell_obs"][(DAY, SYM, "stop_loss")]
        self.assertEqual(st["since"], T0)
        self.assertEqual(st["first_hit_at"], T0)
        self.assertEqual(st["low"], 8.95)
        # 5m stop window counted from T0 -> fires at T0+300, not T0+540.
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0 + 299, 8.95))
        self.assertTrue(mod._confirm_sell(DAY, SYM, "stop_loss", T0 + 300, 8.95))

    def test_stop_loss_then_reduce_inherits_earlier_clock(self):
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0, 9.0))
        self.assertFalse(mod._confirm_sell(DAY, SYM, "reduce", T0 + 120, 8.95))
        rd = mod._STATE["sell_obs"][(DAY, SYM, "reduce")]
        self.assertEqual(rd["since"], T0)
        self.assertEqual(rd["first_hit_at"], T0)
        self.assertEqual(rd["low"], 8.95)
        # reduce has its own 15m window from inherited T0.
        self.assertFalse(mod._confirm_sell(DAY, SYM, "reduce", T0 + 899, 8.95))
        self.assertTrue(mod._confirm_sell(DAY, SYM, "reduce", T0 + 900, 8.95))

    def test_existing_risk_entry_syncs_sibling_before_rebound_judgement(self):
        mod._STATE["sell_obs_day"] = DAY
        mod._STATE["sell_obs"] = {
            (DAY, SYM, "stop_loss"): {
                "since": T0 + 100, "rounds": 1, "low": 9.2, "line": 9.9,
                "why": "pending", "first_hit_at": T0 + 100},
            (DAY, SYM, "reduce"): {
                "since": T0, "rounds": 1, "low": 8.9, "line": 8.7,
                "why": "pending", "first_hit_at": T0},
        }
        # last=9.05 is below old stop low 9.2 but +1.69% above sibling low 8.9:
        # the sync must adopt 8.9 BEFORE the bounce test.
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0 + 200, 9.05))
        st = mod._STATE["sell_obs"][(DAY, SYM, "stop_loss")]
        rd = mod._STATE["sell_obs"][(DAY, SYM, "reduce")]
        self.assertEqual(st["low"], 8.9)
        self.assertEqual(st["since"], T0)
        self.assertEqual(st["first_hit_at"], T0)
        self.assertEqual(st["why"], "rebound")
        self.assertEqual(st["line"], 9.9)
        self.assertEqual(rd["line"], 8.7)
        self.assertEqual(rd["low"], 8.9)
        # Inherited anchor makes stop_loss confirm at T0+300.
        self.assertTrue(mod._confirm_sell(DAY, SYM, "stop_loss", T0 + 300, 9.05))

    # Inherit risk sibling anchor/low without touching unrelated keys.
    def test_inherit_risk_helper_merges_anchor_and_low_only(self):
        obs = {
            (DAY, SYM, "stop_loss"): {
                "since": T0, "first_hit_at": T0, "low": 8.5, "line": 9.5},
            (DAY, SYM, "reduce"): {
                "since": T0 + 50, "first_hit_at": T0 + 50, "low": 8.8,
                "line": 8.9},
        }
        mod._sell_obs_inherit_risk(DAY, obs)
        st = obs[(DAY, SYM, "stop_loss")]
        rd = obs[(DAY, SYM, "reduce")]
        self.assertEqual(rd["since"], T0)
        self.assertEqual(rd["first_hit_at"], T0)
        self.assertEqual(rd["low"], 8.5)
        self.assertEqual(rd["line"], 8.9)
        self.assertEqual(st["line"], 9.5)

    def test_risk_clear_with_last_is_monotonic_but_take_profit_clears(self):
        mod._STATE["sell_obs"] = {
            (DAY, SYM, "stop_loss"): {"line": 10.0, "since": T0},
            (DAY, SYM, "take_profit"): {"line": 10.0, "since": T0},
        }
        mod._sell_obs_clear(DAY, SYM, "stop_loss", 10.2)
        self.assertIn((DAY, SYM, "stop_loss"), mod._STATE["sell_obs"])
        mod._sell_obs_clear(DAY, SYM, "take_profit", 10.2)
        self.assertNotIn((DAY, SYM, "take_profit"), mod._STATE["sell_obs"])
        # No-last keeps unconditional clear (fixtures/manual).
        mod._sell_obs_clear(DAY, SYM, "stop_loss")
        self.assertNotIn((DAY, SYM, "stop_loss"), mod._STATE["sell_obs"])
        # Rollback tier keeps the legacy buffer clear for risk legs.
        mod._STATE["sell_obs"][(DAY, SYM, "stop_loss")] = {"line": 10.0}
        mod.PARAMS["sell_confirm_monotonic_enabled"] = False
        mod._sell_obs_clear(DAY, SYM, "stop_loss", 10.2)
        self.assertNotIn((DAY, SYM, "stop_loss"), mod._STATE["sell_obs"])

    # Probe guard still emits the hit (diagnostic only) when monotonic is on.
    def test_probe_guard_emits_hit_with_monotonic_and_ladder_has_no_new_key(self):
        def _ctx():
            bars = [{"high": 10.2, "low": 9.8, "close": 10.0} for _ in range(6)]
            return {
                "symbol": "600000.SH", "day": "20261217", "weekday": 4,
                "closed_days": [], "hhmm": "09:33", "trading_day": True,
                "last_price": 9.14, "prev_close": 10.0, "volume_ratio": 1.0,
                "position_qty": 1000, "position_cost": 10.0,
                "bars_closed": bars, "flow_today_pct": 0.0,
            }
        p_on = dict(lex.PARAMS, sell_confirm_monotonic_enabled=True,
                    protective_waterline_enabled=False)
        p_off = dict(lex.PARAMS, sell_confirm_monotonic_enabled=False,
                     protective_waterline_enabled=False)
        c_on, c_off = _ctx(), _ctx()
        self.assertIsNotNone(lex.rule_stop_loss(p_on, c_on))
        self.assertEqual(c_on.get("_stop_guard_reason"), "stop_loss_probe")
        self.assertIsNone(lex.rule_stop_loss(p_off, c_off))
        self.assertEqual(c_off.get("_stop_guard_reason"), "stop_loss_probe")
        # Ladder hit keeps no new summary key and no probe skip; unhit path keeps
        # the legacy summary skip.
        mod.rule_reduce_position = lambda p, c: None
        mod.rule_take_profit_clear = lambda p, c: None
        mod.rule_take_profit = lambda p, c: None
        hit = {"side": "sell", "symbol": SYM, "short_code": "SL300489",
               "qty": 100, "price": 9.0, "amount": 900.0}

        def _hit_rule(p, c):
            c["_stop_guard_reason"] = "stop_loss_probe"
            c["_tp_line_price"] = 9.0
            return hit
        mod.rule_stop_loss = _hit_rule
        summary = {"skipped": [], "below_cost": []}
        c = {"day": DAY}
        mod._run_round_sell_ladder(SYM, c, DAY, T0, 9.0, summary, None)
        self.assertNotIn("stop_probe_arms", summary)
        self.assertFalse([r for r in summary["skipped"]
                          if r.get("reason") == "stop_loss_probe"])
        self.assertIn("sell_confirm_pending",
                      [r.get("reason") for r in summary["skipped"]])

        def _miss_rule(p, c):
            c["_stop_guard_reason"] = "stop_loss_probe"
            return None
        mod.rule_stop_loss = _miss_rule
        summary2 = {"skipped": [], "below_cost": []}
        mod._run_round_sell_ladder(SYM, {"day": DAY}, DAY, T0, 9.0,
                                   summary2, None)
        self.assertIn("stop_loss_probe",
                      [r.get("reason") for r in summary2["skipped"]])

    def test_rollback_tier_restores_legacy_rebound_and_v1(self):
        mod.PARAMS["sell_confirm_monotonic_enabled"] = False
        mod.PARAMS["buy_confirm_monotonic_enabled"] = False
        self.assertFalse(mod._confirm_sell(DAY, SYM, "reduce", T0, 9.0))
        self.assertFalse(mod._confirm_sell(DAY, SYM, "reduce", T0 + 120, 9.10))
        e = mod._STATE["sell_obs"][(DAY, SYM, "reduce")]
        self.assertEqual(e["since"], T0 + 120)
        self.assertEqual(e["rounds"], 1)
        self.assertEqual(e["why"], "rebound")
        line = mod._sell_obs_snapshot_encode(DAY, T0)
        self.assertTrue(line.startswith("SELL_OBS_SNAP v=1 "))
        # Rollback buy path still restarts after a real gap > reset.
        mod._STATE["buy_seen"][SYM] = [T0 - 1000.0]
        self.assertEqual(mod._buy_confirm_record(SYM, T0),
                         (False, "confirm_restart"))
        self.assertEqual(mod._STATE["buy_seen"][SYM], [])
        # T leg never enters the shared buy confirmation episode.
        self.assertEqual(mod._intent_of(
            {"side": "buy", "short_code": "t0:300489"}, 0), "t_leg")
        # Source anchors locked by earlier gates stay unique.
        src = _source()
        self.assertEqual(src.count('entry["low"] = low'), 1)
        self.assertEqual(src.count('entry["why"] = "rebound"'), 1)
        self.assertEqual(src.count("float(reb) > 0"), 1)
        self.assertEqual(src.count("def _confirm_sell(day, symbol, kind, now, last, rebound=True):"), 1)
        self.assertEqual(src.count("_confirm_sell("), 6)  # def + 5 call sites
        self.assertEqual(src.count("rebound=False)"), 1)
        self.assertNotIn("_legacy_position", src)


class BuyConfirmMonotonicTest(unittest.TestCase):
    def setUp(self):
        self._saved_state = dict(mod._STATE)
        self._saved_params = dict(mod.PARAMS)
        _state_reset()
        mod.PARAMS.clear()
        mod.PARAMS.update(_base_params())

    def tearDown(self):
        mod._STATE.clear()
        mod._STATE.update(self._saved_state)
        mod.PARAMS.clear()
        mod.PARAMS.update(self._saved_params)

    def test_new_and_add_share_one_episode(self):
        mod.PARAMS.update({"buy_confirm_rounds": 2,
                           "buy_confirm_min_gap_sec": 60,
                           "buy_confirm_min_span_sec": 120,
                           "buy_confirm_reset_sec": 300})
        self.assertEqual(mod._buy_confirm_record(SYM, T0), (True, ""))
        mod._buy_confirm_note_intent(SYM, "new")
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 70), (True, ""))
        mod._buy_confirm_note_intent(SYM, "add")
        self.assertEqual(mod._STATE["buy_intent"][SYM], "both")
        self.assertEqual(mod._buy_confirm_verdict(SYM, T0 + 70),
                         (False, "confirm_span_60_of_120"))
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 130), (True, ""))
        self.assertEqual(mod._buy_confirm_verdict(SYM, T0 + 130), (True, ""))
        # Invalid intent is ignored.
        mod._buy_confirm_note_intent(SYM, "t_leg")
        self.assertEqual(mod._STATE["buy_intent"][SYM], "both")

    def test_real_gap_over_reset_restarts_and_missing_knob_fails_closed(self):
        self.assertEqual(mod._buy_confirm_record(SYM, T0), (True, ""))
        mod._buy_confirm_note_intent(SYM, "new")
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 301),
                         (False, "confirm_restart"))
        self.assertEqual(mod._STATE["buy_seen"][SYM], [])
        self.assertNotIn(SYM, mod._STATE["buy_intent"])
        mod.PARAMS.pop("buy_confirm_min_span_sec")
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 302),
                         (False, "buy_confirm_span_missing"))

    # SCAN-GEN-RESET 2026-12-30: sliced full-scan revisit (> reset wall clock)
    # must keep the episode while consecutive scan generations observe the signal.
    def test_scan_generation_keeps_episode_across_slow_revisit(self):
        mod.PARAMS.update({"buy_confirm_rounds": 2,
                           "buy_confirm_min_gap_sec": 60,
                           "buy_confirm_min_span_sec": 120,
                           "buy_confirm_reset_sec": 300})
        self.assertEqual(mod._buy_confirm_record(SYM, T0, 1), (True, ""))
        # Revisit 360 s later in the next scan generation: no confirm_restart.
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 360, 2), (True, ""))
        self.assertEqual(mod._buy_confirm_verdict(SYM, T0 + 360), (True, ""))
        self.assertEqual(len(mod._STATE["buy_seen"][SYM]), 2)
        # A missing intervening generation means the signal dropped -> restart.
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 1080, 4),
                         (False, "confirm_restart"))
        self.assertEqual(mod._STATE["buy_seen"][SYM], [])
        self.assertNotIn(SYM, mod._STATE["buy_intent"])
        self.assertNotIn(SYM, mod._STATE["buy_seen_gen"])
        # After restart the next generation starts from one observation.
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 1440, 5), (True, ""))
        self.assertEqual(mod._buy_confirm_verdict(SYM, T0 + 1440),
                         (False, "confirm_rounds_1_of_2"))

    # A fast revisit (< gap) inside the next generation must not look like an
    # absent generation on the following pass.
    def test_scan_generation_gap_pending_keeps_continuity(self):
        mod.PARAMS.update({"buy_confirm_rounds": 2,
                           "buy_confirm_min_gap_sec": 60,
                           "buy_confirm_min_span_sec": 120,
                           "buy_confirm_reset_sec": 300})
        self.assertEqual(mod._buy_confirm_record(SYM, T0, 1), (True, ""))
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 30, 2),
                         (False, "confirm_gap_pending"))
        self.assertEqual(mod._STATE["buy_seen_gen"][SYM], 2)
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 70, 3), (True, ""))
        self.assertEqual(mod._buy_confirm_verdict(SYM, T0 + 70),
                         (False, "confirm_span_60_of_120"))
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 130, 4), (True, ""))
        self.assertEqual(mod._buy_confirm_verdict(SYM, T0 + 130), (True, ""))

    # Full-scan passes and run_round advance the generation; restored snapshots
    # resume on the current generation so a reload does not force a restart.
    def test_scan_generation_wiring_and_restore(self):
        src = _source()
        self.assertIn('"buy_seen_gen": {}', src)
        self.assertIn('"buy_scan_gen": 0', src)
        self.assertIn("def _buy_scan_gen_next():", src)
        self.assertIn("_buy_scan_gen_next()", src)
        self.assertIn("_buy_confirm_record(symbol, now_ts)", src)
        self.assertIn('gens[symbol] = int(_to_float(_STATE.get("buy_scan_gen"), 0.0) or 0)', src)
        # Restore assigns the current generation; next pass is current+1.
        mod._STATE["buy_scan_gen"] = 7
        mod._STATE["buy_seen"][SYM] = [T0 - 240]
        mod._STATE["buy_seen_gen"][SYM] = 7
        self.assertEqual(mod._buy_confirm_record(SYM, T0 + 360, 8), (True, ""))
        self.assertEqual(mod._buy_confirm_verdict(SYM, T0 + 360), (True, ""))

    # Early buy record is consumed by the gates without a second record call.
    def test_buy_gates_consume_early_record_without_second_record(self):
        mod.PARAMS.update({
            "max_signal_vwap_premium_pct": 0.0,
            "max_positions": 0,
            "entry_price_mode": "",
        })
        mod._STATE["buy_seen"][SYM] = [T0, T0 + 120]
        calls = []
        orig_record = mod._buy_confirm_record
        mod._buy_confirm_record = lambda s, n: calls.append((s, n)) or (True, "")
        orig_guard = mod._asset_guard_ok
        orig_risk = mod._risk_reason
        orig_vwap = mod._vwap_of
        mod._asset_guard_ok = lambda total, cash, positions: True
        mod._risk_reason = lambda symbol: ""
        mod._vwap_of = lambda ctx: (10.0, "")
        try:
            sig = {"side": "buy", "kind": "dragon", "symbol": SYM,
                   "short_code": "DR300489", "price": 10.0, "qty": 100,
                   "amount": 1000.0}
            ctx = {"last_price": 10.0, "_buy_confirm_early": True,
                   "_buy_confirm_early_ok": True, "_buy_confirm_early_why": ""}
            res = mod._run_round_buy_gates(
                None, SYM, ctx, dict(sig), "DR300489", DAY, T0 + 130,
                {"skipped": []}, {}, [], True, 0.0, None, False,
                100000.0, 100000.0, 1, "add", None)
            self.assertIsNotNone(res)
            self.assertEqual(calls, [])
            self.assertEqual(mod._STATE["buy_intent"][SYM], "add")
            # Early record failure reason is consumed verbatim.
            ctx2 = {"last_price": 10.0, "_buy_confirm_early": True,
                    "_buy_confirm_early_ok": False,
                    "_buy_confirm_early_why": "confirm_rounds_1_of_2"}
            summary2 = {"skipped": []}
            res2 = mod._run_round_buy_gates(
                None, SYM, ctx2, dict(sig), "DR300489", DAY, T0 + 130,
                summary2, {}, [], True, 0.0, None, False,
                100000.0, 100000.0, 1, "add", None)
            self.assertIsNone(res2)
            self.assertEqual(summary2["skipped"][-1]["reason"],
                             "confirm_rounds_1_of_2")
            self.assertEqual(calls, [])
        finally:
            mod._buy_confirm_record = orig_record
            mod._asset_guard_ok = orig_guard
            mod._risk_reason = orig_risk
            mod._vwap_of = orig_vwap

    # Source-order and bull fallback locks for the early buy record.
    # Source-order locks for early buy record and ported buy admission (no bull order fallback).
    def test_buy_early_record_source_order_no_bull_order(self):
        src = _source()
        i_sorted = src.index("for kind in sorted(_PORTED_RULES):")
        i_early = src.index('_early_on = bool(PARAMS.get("buy_confirm_monotonic_enabled"))',
                            i_sorted)
        i_rec_round = src.index("_buy_rec_round = {}", i_sorted - 3000)
        i_append = src.index("_ported_hits.append((kind, hit, _mode))", i_sorted)
        i_guard = src.index('if _side == "buy" and (sell_hit or _sell_pending):', i_append)
        i_sig = src.index("signals.append((_hit, _mode))", i_guard)
        self.assertLess(i_sorted, i_early)
        self.assertLess(i_rec_round, i_sorted)
        self.assertLess(i_early, i_append)
        self.assertLess(i_append, i_guard)
        self.assertLess(i_guard, i_sig)
        self.assertNotIn('signals = [(bull, "live")]', src)
        self.assertNotIn("if not signals and bull and not sell_hit and not _sell_pending:", src)
        self.assertNotIn("if _side == \"buy\" and (sell_hit or _sell_pending or bull):", src)
        self.assertIn("bull = rule_pullback_buy(PARAMS, ctx)", src)
        self.assertIn('ctx["_sell_bull_active"] = True', src)
        self.assertIn("_line_shift_tally(_shifted_lines(PARAMS, ctx), symbol)", src)
        for token in ("_ns_confirm_early", "_ns_confirm_early_why",
                      "n_shape_confirm_observe_early",
                      "if kind == \"n_shape\":"):
            self.assertIn(token, src)

    # Buy placement clears the buy episode only after a successful place.
    def test_buy_place_clears_episode_only_on_success(self):
        orig = {}
        for name in ("_bucket_view", "sizing_cap", "_buy_retry_gate",
                     "_open_buys_record", "_buy_retry_record", "_place",
                     "rule_cash_ok", "rule_amount_cap_ok"):
            orig[name] = getattr(mod, name, None)
        placed = []
        mod._bucket_view = lambda *a, **k: {"industry_known": True,
                                            "cluster_set": True}
        mod.sizing_cap = lambda ctx, positions, intent, pending, kind=None: (
            ctx["signal_amount"], "", "")
        mod._buy_retry_gate = lambda *a, **k: None
        mod._open_buys_record = lambda *a, **k: None
        mod._buy_retry_record = lambda *a, **k: None
        mod.rule_cash_ok = lex.rule_cash_ok
        mod.rule_amount_cap_ok = lex.rule_amount_cap_ok
        mod.PARAMS.update({"min_cash_reserve": 0, "order_amount_cap": 0,
                           "zero_amount": 0, "min_order_amount": 0,
                           "min_open_lots": 0, "lot_size": 100,
                           "exec_price_policy_enabled": False})
        ok_result = [False]

        # Fake placement helper flips outcome for failure/success paths.
        def fake_place(ctx, signal):
            placed.append(dict(signal))
            return (ok_result[0], "ok" if ok_result[0] else "rejected")
        mod._place = fake_place
        try:
            mod._STATE["buy_seen"][SYM] = [T0, T0 + 70]
            mod._STATE["buy_intent"][SYM] = "new"
            mod._STATE["buy_amounts"] = {}
            sig = {"side": "buy", "kind": "dragon", "symbol": SYM,
                   "short_code": "DR300489", "price": 9.0, "qty": 100,
                   "amount": 900.0}
            ctx = {"last_price": 9.0, "available_cash": 100000.0,
                   "total_asset": 100000.0, "signal_amount": 900.0}
            pending = []
            summary = {"skipped": [], "placed": []}
            # Failure path must keep the buy episode and pending rows empty.
            cash = mod._run_round_buy_place(
                None, SYM, ctx, sig, "DR300489", 9.0, DAY, summary, [],
                {}, pending, 100000.0, 100000.0, "add", False)
            self.assertEqual(len(placed), 1)
            self.assertIn(SYM, mod._STATE["buy_seen"])
            self.assertEqual(mod._STATE["buy_intent"][SYM], "new")
            self.assertEqual(pending, [])
            # Success path clears the episode and records the final price/amount.
            ok_result[0] = True
            cash = mod._run_round_buy_place(
                None, SYM, ctx, sig, "DR300489", 9.0, DAY, summary, [],
                {}, pending, 100000.0, 100000.0, "add", False)
            self.assertNotIn(SYM, mod._STATE["buy_seen"])
            self.assertNotIn(SYM, mod._STATE["buy_intent"])
            self.assertEqual(len(pending), 1)
            self.assertEqual(pending[0]["price"], 9.0)
            self.assertEqual(pending[0]["qty"], 100.0)
            self.assertIn((DAY, SYM), mod._STATE["buy_amounts"])
            self.assertEqual(mod._STATE["buy_amounts"][(DAY, SYM)], 900.0)
            self.assertIn("DR300489", summary["placed"])
            self.assertIsNotNone(cash)
        finally:
            for name, val in orig.items():
                if val is None:
                    try:
                        delattr(mod, name)
                    except AttributeError:
                        pass
                else:
                    setattr(mod, name, val)

    # Prune drops only today's risk legs and never touches buy_seen.
    def test_prune_positions_only_drops_today_risk_legs_and_never_buy_seen(self):
        key_a_sl = (DAY, "000001.SZ", "stop_loss")
        key_a_rd = (DAY, "000001.SZ", "reduce")
        key_a_tp = (DAY, "000001.SZ", "take_profit")
        key_a_tc = (DAY, "000001.SZ", "take_profit_clear")
        key_b_sl = (DAY, "000002.SZ", "stop_loss")
        key_c_sl = (DAY, "000003.SZ", "stop_loss")
        key_old = ("20261224", "000001.SZ", "stop_loss")
        key_gone = (DAY, "000099.SZ", "stop_loss")
        mod._STATE["sell_obs"] = {
            key_a_sl: {}, key_a_rd: {}, key_a_tp: {}, key_a_tc: {},
            key_b_sl: {}, key_c_sl: {}, key_old: {}, key_gone: {},
        }
        mod._STATE["buy_seen"]["000001.SZ"] = [T0]
        positions = {"000001.SZ": {"qty": 0},
                     "000002.SZ": {"qty": 100},
                     "000003.SZ": "bad"}
        mod._sell_obs_prune_positions(DAY, positions)
        obs = mod._STATE["sell_obs"]
        self.assertNotIn(key_a_sl, obs)
        self.assertNotIn(key_a_rd, obs)
        self.assertIn(key_a_tp, obs)
        self.assertIn(key_a_tc, obs)
        self.assertIn(key_b_sl, obs)
        self.assertIn(key_c_sl, obs)
        self.assertIn(key_old, obs)
        self.assertNotIn(key_gone, obs)
        self.assertIn("000001.SZ", mod._STATE["buy_seen"])
        # None positions is a no-op; {} clears today's risk legs only.
        mod._sell_obs_prune_positions(DAY, None)
        self.assertIn(key_b_sl, obs)
        mod._sell_obs_prune_positions(DAY, {})
        self.assertNotIn(key_b_sl, obs)
        self.assertNotIn(key_c_sl, obs)
        self.assertIn(key_a_tp, obs)
        self.assertIn(key_old, obs)
        self.assertIn("000001.SZ", mod._STATE["buy_seen"])


class SnapshotV2Test(unittest.TestCase):
    def setUp(self):
        self._saved_state = dict(mod._STATE)
        self._saved_params = dict(mod.PARAMS)
        _state_reset()
        mod.PARAMS.clear()
        mod.PARAMS.update(_base_params())

    def tearDown(self):
        mod._STATE.clear()
        mod._STATE.update(self._saved_state)
        mod.PARAMS.clear()
        mod.PARAMS.update(self._saved_params)

    def _entry(self, since=T0, rounds=2, low=9.0, line=9.5, why="pending"):
        return {"since": since, "rounds": rounds, "low": low, "line": line,
                "first_hit_at": since, "why": why}

    def test_encode_and_parse_v2_roundtrip_fixed_order(self):
        mod._STATE["sell_obs_day"] = DAY
        mod._STATE["sell_obs"] = {
            (DAY, "000001.SZ", "reduce"): self._entry(T0 + 50),
            (DAY, "000001.SZ", "stop_loss"): self._entry(T0, low=8.9, line=None),
            (DAY, "600000.SH", "reduce"): self._entry(T0 + 10),
        }
        mod._STATE["buy_seen"] = {"600000.SH": [T0 + 1, T0 + 70],
                                  "000002.SZ": [T0 + 5, T0 + 5]}
        mod._STATE["buy_intent"] = {"600000.SH": "both", "000002.SZ": "new"}
        line = mod._sell_obs_snapshot_encode(DAY, T0 + 100)
        self.assertTrue(all(ord(c) < 128 for c in line))
        self.assertTrue(line.startswith("SELL_OBS_SNAP v=2 "))
        # n = e + b total.
        fields = line.split(" ")[5:]
        self.assertEqual(len(fields), 5)
        self.assertIn(" n=5", line)
        e_idx = [i for i, f in enumerate(fields) if f.startswith("e=")]
        b_idx = [i for i, f in enumerate(fields) if f.startswith("b=")]
        self.assertEqual(len(e_idx), 3)
        self.assertEqual(len(b_idx), 2)
        self.assertLess(max(e_idx), min(b_idx))
        # e sorted by (kind, symbol); b sorted by symbol.
        e_keys = [tuple(f[2:].split("|")[:2]) for f in
                  (fields[i] for i in e_idx)]
        self.assertEqual(e_keys, sorted(e_keys, key=lambda x: (x[0], x[1])))
        b_keys = [fields[i][2:].split("|")[0] for i in b_idx]
        self.assertEqual(b_keys, sorted(b_keys))
        doc, why = mod._sell_obs_snapshot_parse(line)
        self.assertEqual(why, "ok")
        self.assertEqual(len(doc["entries"]), 3)
        self.assertEqual(doc["buys"]["600000.SH"],
                         {"first_at": T0 + 1, "last_at": T0 + 70,
                          "rounds": 2, "intent": "both"})
        self.assertEqual(doc["buys"]["000002.SZ"]["rounds"], 2)
        self.assertEqual(doc["buys"]["000002.SZ"]["first_at"],
                         doc["buys"]["000002.SZ"]["last_at"])

    # v1 parse compatibility and v1/v2 encode switch matrix.
    def test_v1_parse_and_switch_matrix(self):
        v1 = "SELL_OBS_SNAP v=1 day=%s at=%d n=0" % (DAY, int(T0))
        doc, why = mod._sell_obs_snapshot_parse(v1)
        self.assertEqual(why, "ok")
        self.assertEqual(doc["entries"], {})
        self.assertEqual(doc["buys"], {})
        mod._STATE["buy_seen"] = {"600000.SH": [T0, T0 + 70]}
        mod._STATE["buy_intent"] = {"600000.SH": "new"}
        mod.PARAMS["buy_confirm_monotonic_enabled"] = False
        mod.PARAMS["sell_confirm_monotonic_enabled"] = True
        line = mod._sell_obs_snapshot_encode(DAY, T0)
        self.assertTrue(line.startswith("SELL_OBS_SNAP v=2 "))
        self.assertNotIn(" b=", line)
        self.assertIn(" n=0", line)
        mod.PARAMS["sell_confirm_monotonic_enabled"] = False
        line = mod._sell_obs_snapshot_encode(DAY, T0)
        self.assertTrue(line.startswith("SELL_OBS_SNAP v=1 "))
        self.assertEqual(line, v1)

    def test_v2_parser_strict_rejections(self):
        prefix = "SELL_OBS_SNAP v=2 day=%s at=%d " % (DAY, int(T0))
        good_e = "e=stop_loss|300489.SZ|%d|2|9.0|9.5|%d|pending" % (
            int(T0), int(T0))
        good_b = "b=300489.SZ|%d|%d|2|add" % (int(T0), int(T0 + 60))
        bad_lines = [
            # v1 carrying b=
            "SELL_OBS_SNAP v=1 day=%s at=%d n=1 %s" % (DAY, int(T0), good_b),
            # unknown token
            prefix + "n=1 x=foo",
            # mixed order: e after b
            prefix + "n=2 " + good_b + " " + good_e,
            # duplicate e key
            prefix + "n=2 " + good_e + " " + good_e,
            # duplicate b symbol
            prefix + "n=2 " + good_b + " " + good_b,
            # invalid intent
            prefix + "n=1 b=300489.SZ|1|1|1|bad",
            # b rounds < 1
            prefix + "n=1 b=300489.SZ|1|1|0|new",
            # b rounds == 1 but first != last
            prefix + "n=1 b=300489.SZ|1|2|1|new",
            # b first > last
            prefix + "n=1 b=300489.SZ|2|1|2|new",
            # non-finite
            prefix + "n=1 b=300489.SZ|nan|1|1|new",
            prefix + "n=1 e=reduce|300489.SZ|inf|2|9.0|-|-|pending",
            # n mismatch
            prefix + "n=2 " + good_e,
            # non-ASCII
            prefix + "n=1 b=300489.SZ|1|1|1|new" + "\x80",
        ]
        for bad in bad_lines:
            self.assertIsNone(mod._sell_obs_snapshot_parse(bad)[0], bad)
        # > 64 total e+b entries
        chunks = ["e=reduce|%06d.SZ|1|1|9.0|-|-|pending" % i
                  for i in range(65)]
        over = prefix + "n=65 " + " ".join(chunks)
        self.assertIsNone(mod._sell_obs_snapshot_parse(over)[0])
        # line > 4096 chars
        long_line = prefix + "n=0" + " " * 4100
        self.assertIsNone(mod._sell_obs_snapshot_parse(long_line)[0])
        # Valid single b with first == last still parses.
        ok_line = prefix + "n=1 b=300489.SZ|5|5|1|new"
        doc, why = mod._sell_obs_snapshot_parse(ok_line)
        self.assertEqual(why, "ok")
        self.assertEqual(doc["buys"]["300489.SZ"]["rounds"], 1)

    def test_restore_merges_buys_intents_and_backfills_rounds(self):
        mod._STATE["buy_seen"]["300489.SZ"] = [T0 + 100]
        mod._STATE["buy_intent"]["300489.SZ"] = "add"
        snap = ("SELL_OBS_SNAP v=2 day=%s at=%d n=1 "
                "b=300489.SZ|%d|%d|1|new" % (DAY, int(T0), int(T0), int(T0)))
        mod.PARAMS["sell_obs_snapshot"] = snap
        positions = {"300489.SZ": {"qty": 100}}
        mod._sell_obs_restore(DAY, T0 + 130, positions)
        seen = mod._STATE["buy_seen"]["300489.SZ"]
        self.assertEqual(seen[0], T0)
        self.assertEqual(seen[-1], T0 + 100)
        self.assertEqual(len(seen), 2)  # one + one merged -> rounds 2
        self.assertEqual(mod._STATE["buy_intent"]["300489.SZ"], "both")
        self.assertEqual(mod._STATE["buy_seen_day"], DAY)
        # Re-encode stays parseable (rounds==2 with first<last).
        re_line = mod._sell_obs_snapshot_encode(DAY, T0 + 140)
        self.assertIn("b=300489.SZ|%s|%s|2|both" % (float(T0), float(T0 + 100)),
                      re_line)
        doc, why = mod._sell_obs_snapshot_parse(re_line)
        self.assertEqual(why, "ok")
        self.assertEqual(doc["buys"]["300489.SZ"]["rounds"], 2)
        # A 3-round snapshot inherits max rounds and longer span.
        _state_reset()
        mod._STATE["buy_seen"]["300489.SZ"] = [T0 + 100, T0 + 160]
        mod._STATE["buy_intent"]["300489.SZ"] = "new"
        snap = ("SELL_OBS_SNAP v=2 day=%s at=%d n=1 "
                "b=300489.SZ|%d|%d|3|add" % (DAY, int(T0), int(T0),
                                              int(T0 + 200)))
        mod.PARAMS["sell_obs_snapshot"] = snap
        mod._STATE["sell_obs_restore_day"] = ""
        mod._sell_obs_restore(DAY, T0 + 230, positions)
        seen = mod._STATE["buy_seen"]["300489.SZ"]
        self.assertEqual(seen[0], T0)
        self.assertEqual(seen[-1], T0 + 200)
        self.assertEqual(len(seen), 3)
        self.assertEqual(mod._STATE["buy_intent"]["300489.SZ"], "both")

    # Restoring v2 syncs risk siblings and honors the buy switch gate.
    def test_restore_risk_sibling_sync_and_buy_switch_off_ignores_b(self):
        snap = ("SELL_OBS_SNAP v=2 day=%s at=%d n=3 "
                "e=reduce|300489.SZ|%d|1|8.8|8.9|%d|pending "
                "e=stop_loss|300489.SZ|%d|1|9.1|9.5|%d|pending "
                "b=300489.SZ|%d|%d|2|new") % (
            DAY, int(T0), int(T0 + 50), int(T0 + 50), int(T0), int(T0),
            int(T0 + 10), int(T0 + 80))
        mod.PARAMS["sell_obs_snapshot"] = snap
        mod.PARAMS["buy_confirm_monotonic_enabled"] = False
        positions = {"300489.SZ": {"qty": 100}}
        mod._sell_obs_restore(DAY, T0 + 100, positions)
        obs = mod._STATE["sell_obs"]
        st = obs[(DAY, "300489.SZ", "stop_loss")]
        rd = obs[(DAY, "300489.SZ", "reduce")]
        self.assertEqual(st["since"], T0)
        self.assertEqual(st["first_hit_at"], T0)
        self.assertEqual(st["low"], 8.8)
        self.assertEqual(rd["since"], T0)
        self.assertEqual(st["line"], 9.5)
        # buy switch off: v2 b= ignored.
        self.assertEqual(mod._STATE["buy_seen"], {})
        self.assertEqual(mod._STATE["buy_seen_day"], "")
        # Restored risk clock continues to confirm at T0+300.
        self.assertTrue(mod._confirm_sell(DAY, "300489.SZ", "stop_loss",
                                          T0 + 300, 8.9))

    def test_emit_refresh_when_only_buys_present_and_restore_wrapper(self):
        mod._STATE["buy_seen"] = {"300489.SZ": [T0, T0 + 70]}
        mod._STATE["buy_intent"] = {"300489.SZ": "new"}
        buf = io.StringIO()
        with redirect_stdout(buf):
            mod._sell_obs_snapshot_emit(DAY, T0)
        self.assertIn("b=300489.SZ|", buf.getvalue())
        # Unchanged body refreshes at half the max age even with entries == {}.
        buf2 = io.StringIO()
        with redirect_stdout(buf2):
            mod._sell_obs_snapshot_emit(DAY, T0 + 300)
        self.assertIn("b=300489.SZ|", buf2.getvalue())
        # Wrapper catches restore exceptions and logs WARN.
        logged = []
        orig_log = mod._log
        orig_restore = mod._sell_obs_restore
        mod._log = lambda msg: logged.append(str(msg))
        mod._sell_obs_restore = lambda *a, **k: (_ for _ in ()).throw(RuntimeError("x"))
        try:
            mod._run_round_restore_obs(DAY, T0, {})
        finally:
            mod._log = orig_log
            mod._sell_obs_restore = orig_restore
        self.assertIn("WARN sell_obs_restore_error", logged)
        src = _source()
        self.assertIn('need = last_body != stable or not _STATE.get("sell_obs_snap_emitted")',
                      src)
        # Day cleanup happens before restore in run_round.
        i_day = src.index('if _STATE.get("buy_seen_day") != day:')
        i_restore = src.index("_run_round_restore_obs(day, now_ts, positions)",
                              i_day)
        self.assertIn('_STATE["buy_seen"] = {}', src[i_day:i_restore])
        self.assertIn('_STATE["buy_intent"] = {}', src[i_day:i_restore])

    def test_restore_wrapper_restores_then_prunes_zero_qty(self):
        mod._STATE["sell_obs_day"] = DAY
        mod._STATE["sell_obs"] = {
            (DAY, "600000.SH", "stop_loss"): self._entry()}
        mod._STATE["sell_obs_restore_day"] = ""
        snap = ("SELL_OBS_SNAP v=2 day=%s at=%d n=1 "
                "e=stop_loss|300489.SZ|%d|2|9.0|9.5|%d|pending") % (
            DAY, int(T0), int(T0), int(T0))
        mod.PARAMS["sell_obs_snapshot"] = snap
        positions = {"300489.SZ": {"qty": 100}, "600000.SH": {"qty": 0}}
        mod._run_round_restore_obs(DAY, T0 + 10, positions)
        obs = mod._STATE["sell_obs"]
        self.assertIn((DAY, "300489.SZ", "stop_loss"), obs)
        self.assertNotIn((DAY, "600000.SH", "stop_loss"), obs)


if __name__ == "__main__":
    unittest.main()
