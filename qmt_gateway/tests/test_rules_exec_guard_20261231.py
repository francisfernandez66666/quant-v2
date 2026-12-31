# test_rules_exec_guard_20261231.py -- pure decision helpers (WP3/4/5).
# Pure ASCII; no broker, no I/O, no live params side effects.
import importlib.util
import os
import unittest

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SRC = os.path.join(GW_DIR, "rules_exec_guard.py")
spec = importlib.util.spec_from_file_location("rules_exec_guard", SRC)
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)


def _cfg(**kw):
    base = {"enabled": True, "min_hold_days": 5, "amp_lookback_days": 5,
            "max_daily_amp_pct": 1.0, "high_giveback_pct": 0.2,
            "max_wait_sec": 1800, "trail_retr_pct": 0.4,
            "stage2_max_wait_sec": 1800, "respect_manual_hold_only": True,
            "stage1_fraction": 0.5, "max_attempts": 99}
    base.update(kw)
    return base


# Minimal flat decision context with dated closed bars for pure helper tests.
def _ctx(**kw):
    base = {"tp_manual": False, "tp_manual_lock": False, "tp_manual_lock_known": True,
            "idle_hold_sessions": 6, "idle_calendar_complete": True,
            "_idle_effective_clear": True, "can_use_qty": 1000.0,
            "position_qty": 1000.0, "lot_size": 100.0, "protective_cost": 10.0,
            "day_high": 10.10, "day_low": 10.02, "prev_close": 10.00,
            "last_price": 10.08, "bid1": 10.08, "up_stop": 11.00,
            "down_stop": 9.00, "bars_closed": [
                {"date": "20261224", "high": 10.05, "low": 10.00, "close": 10.02},
                {"date": "20261225", "high": 10.04, "low": 10.00, "close": 10.01},
                {"date": "20261228", "high": 10.05, "low": 10.00, "close": 10.03},
                {"date": "20261229", "high": 10.04, "low": 10.00, "close": 10.02},
                {"date": "20261230", "high": 10.04, "low": 10.00, "close": 10.02},
                {"date": "20261231", "high": 10.10, "low": 10.02, "close": 10.08},
            ]}
    base.update(kw)
    return base


class RulesExecGuardTest(unittest.TestCase):
    def test_disabled_byte_identical(self):
        params = {"idle_exit_cfg": _cfg(enabled=False)}
        self.assertEqual(guard.idle_exit_eval(params, _ctx(), {}, 1000.0)[:3],
                         ("abstain", None, "disabled"))
        self.assertEqual(guard.signal_heat_pick(params, {}, "20261231", 1.0), [])

    def test_short_code_roundtrip(self):
        sc = guard.idle_exit_short_code(1, 3, "000513.SZ")
        self.assertEqual(sc, "IX103000513")
        self.assertEqual(guard.parse_idle_exit_short(sc), (1, 3, "000513"))
        self.assertEqual(guard.idle_exit_short_code(2, 0, "600519.SH"), "IX200600519")
        self.assertIsNone(guard.parse_idle_exit_short("IX10000051"))
        self.assertIsNone(guard.parse_idle_exit_short("IX103000513x"))
        self.assertIsNone(guard.idle_exit_short_code(3, 0, "000513.SZ"))
        self.assertIsNone(guard.idle_exit_short_code(1, 100, "000513.SZ"))

    def test_arm_and_dated_bars(self):
        params = {"idle_exit_cfg": _cfg()}
        act, px, why, patch = guard.idle_exit_eval(params, _ctx(), {}, 1000.0)
        self.assertEqual((act, why), ("arm", "idle_arm"))
        self.assertAlmostEqual(px, round(10.10 * (1.0 - 0.002), 2))
        self.assertEqual(patch["stage"], 0)
        # Missing / unordered dated bars abstain.
        ctx = _ctx(bars_closed=_ctx()["bars_closed"][:-1])
        self.assertEqual(guard.idle_exit_eval(params, ctx, {}, 1000.0)[0], "abstain")
        bad = _ctx(bars_closed=[dict(r) for r in _ctx()["bars_closed"]])
        bad["bars_closed"][2]["date"] = "20261225"
        self.assertEqual(guard.idle_exit_eval(params, bad, {}, 1000.0)[2], "dated_bars_unproven")

    def test_manual_lock_fail_closed(self):
        params = {"idle_exit_cfg": _cfg()}
        self.assertEqual(guard.idle_exit_eval(params, _ctx(tp_manual_lock=True), {}, 1.0)[2],
                         "manual_lock")
        self.assertEqual(guard.idle_exit_eval(
            params, _ctx(tp_manual_lock=False, tp_manual_lock_known=False), {}, 1.0)[2],
            "manual_lock_unknown")
        self.assertEqual(guard.idle_exit_eval(
            params, _ctx(idle_calendar_complete=False), {}, 1.0)[2], "calendar_unknown")
        self.assertEqual(guard.idle_exit_eval(
            params, _ctx(_idle_effective_clear=False), {}, 1.0)[2],
            "effective_intent_unknown")

    def test_stage1_fraction_and_lot(self):
        params = {"idle_exit_cfg": _cfg()}
        st = {"stage": 1, "target": 10.08, "armed_at": 0.0, "attempt": 0}
        act, px, why, patch = guard.idle_exit_eval(params, _ctx(), st, 100.0)
        self.assertEqual((act, why), ("stage1", "idle_stage1"))
        self.assertEqual(patch["qty"], 500)
        self.assertEqual(patch["attempt"], 1)
        # Timeout branch with last >= max(day_low, cost), no bid hit.
        ctx = _ctx(bid1=9.5, last_price=10.05)
        act, _, why, _ = guard.idle_exit_eval(params, ctx, st, 1900.0)
        self.assertEqual((act, why), ("stage1", "idle_stage1"))
        # Whole-lot floor: smaller can_use abstains.
        self.assertEqual(guard.idle_exit_eval(
            params, _ctx(can_use_qty=50.0), st, 100.0)[2], "stage1_lot_unavailable")

    def test_no_stage2_while_stage1_nonterminal(self):
        params = {"idle_exit_cfg": _cfg()}
        st = {"stage": 2, "stage1_target_qty": 500, "stage1_filled_qty": 300,
              "stage1_inflight_qty": 200, "attempt": 1}
        self.assertEqual(guard.idle_exit_eval(params, _ctx(), st, 2000.0)[2],
                         "stage1_nonterminal")
        st2 = dict(st, stage1_filled_qty=500, stage1_inflight_qty=0.0,
                   stage1_done_at=0.0, peak=10.20)
        act, _, why, patch = guard.idle_exit_eval(
            params, _ctx(last_price=10.15, bid1=10.15), st2, 2000.0)
        self.assertEqual((act, why), ("stage2", "idle_stage2"))
        self.assertEqual(patch["qty"], 1000)

        # Dip-ready, bounded-chase and no-cross branches with premium cap.
    def test_vwap_fill_branches(self):
        params = {"vwap_fill_cfg": _cfg(chase_cap_pct=0.30, quote_max_age_ms=3000),
                  "max_signal_vwap_premium_pct": 5.0}
        quote = {"bid1": 10.00, "ask1": 10.02, "last_price": 10.01,
                 "volume": 1000.0, "amount": 10010.0, "market_tick_at": 1000.0}
        board = {"up_stop": 11.0, "down_stop": 9.0}
        px, why = guard.vwap_fill_decide(params, 10.0, 10.05, quote, board, None)
        self.assertEqual(why, "vwap_fill_dip_ready")
        self.assertLessEqual(px, 10.02)
        px, why = guard.vwap_fill_decide(params, 10.0, 10.00, quote, board, None)
        self.assertEqual(why, "vwap_fill_bounded_chase")
        self.assertLessEqual(px, 10.03)
        px, why = guard.vwap_fill_decide(params, 10.0, 9.90, quote, board, None)
        self.assertIsNone(px)
        self.assertEqual(why, "vwap_fill_no_cross")
        bad = dict(quote, ask1=None)
        self.assertEqual(guard.vwap_fill_decide(params, 10.0, 10.05, bad, board, None),
                         (None, "vwap_fill_quote_unproven"))

        # Bounded ranking, TTL, generation gap and day rollover expiration.
    def test_signal_heat_bounded_selection(self):
        params = {"signal_heat_cfg": {"enabled": True, "ttl_sec": 300, "max_codes": 2,
                                      "max_gen_gap": 1, "retry_cooldown_sec": 30}}
        heat = {
            ("20261231", "000001"): {"day": "20261231", "symbol": "000001",
                                     "short": "DR000001", "at": 900.0, "gen": 5, "score": 1.0},
            ("20261231", "000002"): {"day": "20261231", "symbol": "000002",
                                     "short": "NS000002", "at": 980.0, "gen": 5, "score": 0.5},
            ("20261231", "000003"): {"day": "20261231", "symbol": "000003",
                                     "short": "DB000003", "at": 990.0, "gen": 3, "score": 9.0},
            ("20261230", "000004"): {"day": "20261230", "symbol": "000004",
                                     "short": "D000004", "at": 990.0, "gen": 5, "score": 9.0},
        }
        picked = guard.signal_heat_pick(params, heat, "20261231", 1000.0,
                                        blocked_syms={"000001"}, orders=set(),
                                        live_shorts=set(), current_gen=5)
        self.assertEqual([x[0] for x in picked], ["000002"])
        kept = guard.signal_heat_expire(params, heat, "20261231", 1000.0, current_gen=5)
        self.assertEqual(set(kept.keys()), {("20261231", "000001"), ("20261231", "000002")})


if __name__ == "__main__":
    unittest.main()
