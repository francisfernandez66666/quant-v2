# test_exec_price_policy_20261225.py -- EXEC-PRICE-POLICY P0 locks.
#
# Covers the opt-in exec-price policy (exec_price_policy_enabled, default
# false): one fresh quote + bid/ask anchor at placement, spread/crossed/flash
# guards, arrival-mid collars, passive vwap_pullback semantics, final buy
# recheck after sizing/floor/retry, T-leg buy/sell recheck, immutable
# signal_price in the remark, and the legacy rollback wiring.
# NOTE: the 10 tests in test_sell_price_refresh_20261223.py only cover the
# policy=false legacy path; the policy=true path is covered here.
# Pure ASCII by carrier discipline.
import copy
import importlib.util
import os
import sys
import unittest
from datetime import datetime

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, GATEWAY)

import local_executor as lex  # noqa: E402

_SRC_PATH = os.path.join(GATEWAY, "qmt_internal_strategy.py")
_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_exec_price_20261225", _SRC_PATH)
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)

_MISSING = object()
DAY = "20261225"
SYM = "300489.SZ"
T0 = 1000.0


def _source():
    with open(_SRC_PATH, encoding="utf-8") as fh:
        return fh.read()


def _tick(last, bid=None, ask=None, prev_close=None):
    """Raw get_full_tick row (camelCase) for normalize_tick."""
    raw = {"lastPrice": last,
           "lastClose": last if prev_close is None else prev_close,
           "open": last, "high": last, "low": last,
           "volume": 1000, "amount": last * 1000}
    if bid is not None:
        raw["bidPrice"] = [bid]
    if ask is not None:
        raw["askPrice"] = [ask]
    return raw


class FakeContext(object):
    """Minimal ContextInfo with get_full_tick / get_instrument_detail."""

    def __init__(self, ticks=None, detail=None, fail=False):
        self.ticks = ticks or {}
        self.detail = detail
        self.fail = fail
        self.calls = []

    def get_full_tick(self, codes):
        self.calls.append(list(codes))
        if self.fail:
            raise RuntimeError("fresh tick failed")
        out = {}
        for code in codes:
            if code in self.ticks:
                out[code] = self.ticks[code]
        return out

    def get_instrument_detail(self, code):
        return self.detail


# Base params for the opt-in execution-price policy tests.
def _base_params(**overrides):
    p = {
        "exec_price_policy_enabled": True,
        "exec_price_max_slip_bps": 100.0,
        "exec_price_max_spread_pct": 1.0,
        "exec_price_flash_dev_pct": 3.0,
        "exec_price_flash_window_sec": 60.0,
        "sell_hit_buffer_ticks": 2.0,
        "tp_sell_hit_enabled": True,
        "signal_codes": {},
        "min_cash_reserve": 0.0,
        "order_amount_cap": 0.0,
        "zero_amount": 0.0,
        "min_order_amount": 0.0,
        "min_open_lots": 0,
        "lot_size": 100,
    }
    p.update(overrides)
    return p


def _quote(bid, ask, last=None, at=T0):
    mid = (bid + ask) / 2.0 if bid is not None and ask is not None else None
    return {"bid1": bid, "ask1": ask,
            "last_price": last if last is not None else mid,
            "mid": mid, "at": at}


# Minimal isolated state for execution-price policy tests.
def _base_state():
    return {
        "sent": set(), "buy_intents": set(), "buy_amounts": {},
        "buy_seen": {}, "buy_seen_day": "", "buy_intent": {},
        "sell_obs": {}, "sell_obs_day": "", "sell_obs_restore_day": "",
        "sell_obs_snap_body": "", "sell_obs_snap_at": 0.0,
        "sell_obs_snap_emitted": False, "sell_lines": {},
        "warned": {}, "exec_mid_seen": {}, "basis": {}, "basis_day": "",
        "buy_tries": {}, "buy_tries_day": "", "open_buys": {},
        "open_buys_day": "", "t_sealed": {}, "t_sealed_day": "",
        "sell_obs_restore_fail_seen": set(), "sell_obs_counters": {},
        "tick_snapshot": {}, "tick_snapshot_round": None,
        "round_moment": None, "tp_place": {}, "tp_place_clear": {},
        "ops": [], "acct": "", "acct_ok": False, "live": {},
    }


class _Base(unittest.TestCase):
    _INJECTED = {
        "normalize_tick": lex.normalize_tick,
        "_protective_mode": lex._protective_mode,
        "build_remark": lex.build_remark,
        "rule_cash_ok": lex.rule_cash_ok,
        "rule_amount_cap_ok": lex.rule_amount_cap_ok,
    }

    def setUp(self):
        self._saved_state = copy.deepcopy(mod._STATE)
        self._saved_params = dict(mod.PARAMS)
        self._saved_log = mod._log
        self._saved_attrs = {}
        for name, value in self._INJECTED.items():
            self._saved_attrs[name] = getattr(mod, name, _MISSING)
            setattr(mod, name, value)
        mod._STATE.clear()
        mod._STATE.update(_base_state())
        mod.PARAMS.clear()
        mod.PARAMS.update(_base_params())
        self.logs = []
        mod._log = lambda msg: self.logs.append(str(msg))

    def tearDown(self):
        mod._log = self._saved_log
        for name, value in self._saved_attrs.items():
            if value is _MISSING:
                try:
                    delattr(mod, name)
                except AttributeError:
                    pass
            else:
                setattr(mod, name, value)
        mod._STATE.clear()
        mod._STATE.update(self._saved_state)
        mod.PARAMS.clear()
        mod.PARAMS.update(self._saved_params)


class ExecPriceHelperTest(_Base):
    def test_fresh_quote_calls_fresh_tick_once(self):
        ctx = FakeContext(ticks={SYM: _tick(9.30, bid=9.20, ask=9.22,
                                            prev_close=9.0)})
        q = mod._fresh_quote_of(ctx, SYM)
        self.assertEqual(len(ctx.calls), 1)
        self.assertEqual(q["bid1"], 9.20)
        self.assertEqual(q["ask1"], 9.22)
        self.assertAlmostEqual(q["mid"], 9.21)
        self.assertEqual(q["last_price"], 9.30)
        self.assertIn("at", q)
        # Failure / empty tick returns {} (never raises).
        self.assertEqual(mod._fresh_quote_of(FakeContext(fail=True), SYM), {})
        self.assertEqual(mod._fresh_quote_of(FakeContext(), SYM), {})

    def test_sell_uses_bid_anchor_not_last_and_logs_fields(self):
        sig = {"symbol": SYM, "side": "sell", "price": 138.98, "qty": 100,
               "amount": 13898.0, "short_code": "SL300489"}
        fresh = _quote(141.20, 141.30, last=141.30)
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "stop_loss", sig,
            {"day": DAY, "prev_close": 130.0}, fresh)
        self.assertTrue(ok, why)
        self.assertEqual(why, "ok")
        self.assertEqual(out["price"], 141.18)  # bid - 2 ticks, not last
        self.assertEqual(out["amount"], round(100 * 141.18, 2))
        self.assertEqual(out["signal_price"], 138.98)  # immutable decision
        self.assertEqual(sig["price"], 138.98)  # input not mutated
        self.assertNotIn("signal_price", sig)
        line = [x for x in self.logs if x.startswith("exec_price_recalc ")][-1]
        self.assertIn("sym='300489'", line)
        self.assertIn("side=sell", line)
        self.assertIn("snap=138.9800", line)
        self.assertIn("quote_bid=141.2000", line)
        self.assertIn("quote_ask=141.3000", line)
        self.assertIn("mid=141.2500", line)
        self.assertIn("exec=141.18", line)
        self.assertIn("reason=ok", line)

    def test_sell_protective_hit_mode_uses_min_line_and_hit_anchor(self):
        mod.PARAMS["sell_hit_buffer_ticks"] = 2.0
        mod._STATE["sell_lines"] = {(DAY, SYM, "reduce"): 141.00}
        sig = {"symbol": SYM, "side": "sell", "price": 140.00, "qty": 100,
               "amount": 14000.0, "short_code": "RD300489"}
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "reduce", sig,
            {"day": DAY, "prev_close": 130.0},
            _quote(141.20, 141.30, last=141.30))
        self.assertTrue(ok, why)
        # min(line 141.00, bid - 2 ticks 141.18) = 141.00
        self.assertEqual(out["price"], 141.00)

    def test_buy_uses_ask_anchor_not_last_and_collar(self):
        sig = {"symbol": SYM, "side": "buy", "price": 9.18, "qty": 100,
               "amount": 918.0, "short_code": "NS300489"}
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "buy", "new", sig,
            {"day": DAY, "prev_close": 9.0},
            _quote(9.20, 9.22, last=9.30))
        self.assertTrue(ok, why)
        self.assertEqual(out["price"], 9.24)  # ask + 2 ticks, not last
        self.assertEqual(out["amount"], round(100 * 9.24, 2))
        self.assertEqual(out["signal_price"], 9.18)
        # Tighter slip cap rejects a chase instead of clipping to the cap.
        mod._STATE["exec_mid_seen"] = {}
        mod.PARAMS["exec_price_max_slip_bps"] = 10.0
        out2, ok2, why2 = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "buy", "new", sig,
            {"day": DAY, "prev_close": 9.0},
            _quote(9.20, 9.22, last=9.30))
        self.assertFalse(ok2)
        self.assertEqual(why2, "exec_price_above_collar")
        self.assertEqual(out2["price"], 9.18)  # not clipped to collar
        self.assertTrue(any("reason=exec_price_above_collar" in x
                            for x in self.logs))

    def test_vwap_pullback_passive_keeps_limit_and_passed_guard(self):
        mod.PARAMS["entry_price_mode"] = "vwap_pullback"
        sig = {"symbol": SYM, "side": "buy", "price": 9.22, "qty": 100,
               "amount": 922.0, "short_code": "NS300489"}
        # ask_anchor 9.23 > limit 9.22 -> keep the passive limit, never lift.
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "buy", "new", sig,
            {"day": DAY, "prev_close": 9.0},
            _quote(9.20, 9.21, last=9.30))
        self.assertTrue(ok, why)
        self.assertEqual(out["price"], 9.22)
        # ask_anchor 9.17 < limit 9.22 -> min(limit, ask+buffer)=9.17.
        mod._STATE["exec_mid_seen"] = {}
        out2, ok2, why2 = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "buy", "new", sig,
            {"day": DAY, "prev_close": 9.0},
            _quote(9.14, 9.15, last=9.30))
        self.assertTrue(ok2, why2)
        self.assertEqual(out2["price"], 9.17)
        # Market already below the pullback limit -> passed, refuse this round.
        mod._STATE["exec_mid_seen"] = {}
        out3, ok3, why3 = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "buy", "new", sig,
            {"day": DAY, "prev_close": 9.0},
            _quote(9.14, 9.15, last=9.20))
        self.assertFalse(ok3)
        self.assertEqual(why3, "vwap_pullback_passed")
        self.assertEqual(out3["price"], 9.22)

    def test_spread_missing_crossed_and_no_last_fallback(self):
        sig = {"symbol": SYM, "side": "buy", "price": 9.0, "qty": 100,
               "amount": 900.0, "short_code": "NS300489"}
        ctx = {"day": DAY, "prev_close": 9.0}
        # bid missing while last_price is valid: never fall back to last.
        for fresh in (
                {"bid1": None, "ask1": 9.22, "last_price": 9.30, "mid": None},
                {"bid1": 9.20, "ask1": None, "last_price": 9.30, "mid": None},
                {"bid1": 0.0, "ask1": 9.22, "last_price": 9.30, "mid": 9.2},
                {"bid1": 9.20, "ask1": -1.0, "last_price": 9.30, "mid": 9.2}):
            out, ok, why = mod._exec_price_at_placement(
                mod.PARAMS, SYM, "buy", "new", sig, ctx, fresh)
            self.assertFalse(ok)
            self.assertEqual(why, "exec_quote_unavailable")
            self.assertEqual(out["price"], 9.0)
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "buy", "new", sig, ctx,
            _quote(9.25, 9.20, last=9.22))
        self.assertFalse(ok)
        self.assertEqual(why, "exec_quote_crossed")
        self.assertEqual(out["price"], 9.0)
        # spread 5.4% > 1% cap.
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "buy", "new", sig, ctx,
            _quote(9.00, 9.50, last=9.20))
        self.assertFalse(ok)
        self.assertEqual(why, "exec_spread_wide")
        self.assertEqual(out["price"], 9.0)
        # config missing fails closed.
        mod.PARAMS.pop("exec_price_flash_window_sec")
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "buy", "new", sig, ctx,
            _quote(9.20, 9.22, last=9.21))
        self.assertFalse(ok)
        self.assertEqual(why, "exec_price_cfg_missing")

    def test_flash_guard_window_and_recovery(self):
        sig = {"symbol": SYM, "side": "sell", "price": 10.0, "qty": 100,
               "amount": 1000.0, "short_code": "SL300489"}
        ctx = {"day": DAY, "prev_close": 10.0}
        _out, ok, _why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "stop_loss", sig, ctx,
            _quote(9.99, 10.01, last=10.0, at=1000.0))
        self.assertTrue(ok)
        # Mid jumps 4% > 3% inside 60s window -> flash refusal.
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "stop_loss", sig, ctx,
            _quote(10.39, 10.41, last=10.4, at=1030.0))
        self.assertFalse(ok)
        self.assertEqual(why, "exec_quote_flash")
        self.assertEqual(out["price"], 10.0)
        # Outside the flash window the same fresh mid is accepted.
        out2, ok2, why2 = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "stop_loss", sig, ctx,
            _quote(10.39, 10.41, last=10.4, at=1100.0))
        self.assertTrue(ok2, why2)
        self.assertEqual(out2["price"], 10.37)

    def test_collar_uses_arrival_mid_and_pure_line_tp_not_collared(self):
        mod.PARAMS["exec_price_max_spread_pct"] = 5.0
        mod.PARAMS["exec_price_max_slip_bps"] = 50.0
        sig = {"symbol": SYM, "side": "sell", "price": 120.0, "qty": 100,
               "amount": 12000.0, "short_code": "SL300489"}
        ctx = {"day": DAY, "prev_close": 99.0}
        # bid anchor 98.98 vs arrival mid 100 * (1-0.5%) = 99.5 -> below cap.
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "stop_loss", sig, ctx,
            _quote(99.00, 101.00, last=100.0))
        self.assertFalse(ok)
        self.assertEqual(why, "exec_price_below_collar")
        self.assertEqual(out["price"], 120.0)
        # Healthy arrival mid (stale snapshot 120 is NOT the collar base).
        mod._STATE["exec_mid_seen"] = {}
        mod.PARAMS["exec_price_max_spread_pct"] = 1.0
        out2, ok2, why2 = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "stop_loss", sig, ctx,
            _quote(141.20, 141.30, last=141.30))
        self.assertTrue(ok2, why2)
        self.assertEqual(out2["price"], 141.18)
        # Pure line TP (tp_sell_hit_enabled=false) is not collared to mid.
        mod._STATE["exec_mid_seen"] = {}
        mod.PARAMS["tp_sell_hit_enabled"] = False
        mod.PARAMS["exec_price_max_slip_bps"] = 50.0
        mod.PARAMS["exec_price_max_spread_pct"] = 5.0
        tp_sig = {"symbol": SYM, "side": "sell", "price": 120.0, "qty": 100,
                  "amount": 12000.0, "short_code": "TP300489"}
        out3, ok3, why3 = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "take_profit", tp_sig, ctx,
            _quote(99.90, 100.10, last=100.0))
        self.assertTrue(ok3, why3)
        self.assertEqual(out3["price"], 120.0)

    def test_signal_price_preserved_and_not_overwritten(self):
        sig = {"symbol": SYM, "side": "sell", "price": 138.98, "qty": 100,
               "amount": 13898.0, "short_code": "SL300489"}
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "stop_loss", sig,
            {"day": DAY, "prev_close": 130.0},
            _quote(141.20, 141.30, last=141.30))
        self.assertTrue(ok, why)
        self.assertEqual(out["signal_price"], 138.98)
        # An existing signal_price is never overwritten by the recalculation.
        mod._STATE["exec_mid_seen"] = {}
        sig2 = dict(sig, signal_price=138.50)
        out2, ok2, why2 = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "stop_loss", sig2,
            {"day": DAY, "prev_close": 130.0},
            _quote(141.20, 141.30, last=141.30))
        self.assertTrue(ok2, why2)
        self.assertEqual(out2["signal_price"], 138.50)
        self.assertEqual(out2["price"], 141.18)
        # Confirmation windows are untouched by a price recalculation.
        self.assertEqual(mod._STATE["sell_obs"], {})
        self.assertEqual(mod._STATE["buy_seen"], {})


# Wiring and placement-path locks under policy on/off.
class ExecPriceWiringTest(_Base):
    def _patch(self, name, value):
        old = getattr(mod, name)
        setattr(mod, name, value)

        def restore():
            setattr(mod, name, old)
        self.addCleanup(restore)

    # Policy off keeps the legacy sell refresh branch call.
    def test_policy_false_keeps_legacy_refresh_call(self):
        calls = []
        self._patch("_apply_sell_price_refresh",
                    lambda ctx, sym, sig, c: (calls.append(("old", sym))
                                              or (sig, True, "")))
        self._patch("_fresh_quote_of",
                    lambda ctx, sym: calls.append(("new", sym)) or {})
        self._patch("_place", lambda ctx, sig: (True, "ok"))
        mod.PARAMS["exec_price_policy_enabled"] = False
        mod.PARAMS["tp_sell_hit_enabled"] = False
        sig = {"symbol": SYM, "side": "sell", "kind": "stop_loss",
               "short_code": "SL300489", "price": 138.98, "qty": 100,
               "amount": 13898.0}
        summary = {"skipped": [], "placed": []}
        cctx = FakeContext(detail={"UpStopPrice": 160.0, "DownStopPrice": 100.0})
        mod._run_round_sell_order(
            cctx, SYM, {"day": DAY, "prev_close": 130.0, "can_use_qty": 100},
            sig, DAY, summary, 138.98)
        self.assertEqual(calls, [("old", SYM)])
        self.assertEqual(summary["placed"], ["SL300489"])

    # Policy on takes exactly one fresh quote for a sell order.
    def test_policy_true_sell_order_uses_one_fresh_quote(self):
        calls = []
        placed = []
        self._patch("_fresh_quote_of",
                    lambda ctx, sym: (calls.append(sym) or
                                      _quote(141.20, 141.30, last=141.30)))
        self._patch("_apply_sell_price_refresh",
                    lambda *a: calls.append("legacy") or (a[2], True, ""))
        self._patch("_place",
                    lambda ctx, sig: (placed.append(dict(sig)) or True, "ok"))
        sig = {"symbol": SYM, "side": "sell", "kind": "stop_loss",
               "short_code": "SL300489", "price": 138.98, "qty": 100,
               "amount": 13898.0}
        summary = {"skipped": [], "placed": []}
        cctx = FakeContext(detail={"UpStopPrice": 160.0, "DownStopPrice": 100.0})
        mod._run_round_sell_order(
            cctx, SYM, {"day": DAY, "prev_close": 130.0, "can_use_qty": 100},
            sig, DAY, summary, 138.98)
        self.assertEqual(calls, [SYM])
        self.assertEqual(len(placed), 1)
        self.assertEqual(placed[0]["price"], 141.18)
        self.assertEqual(placed[0]["signal_price"], 138.98)
        self.assertEqual(placed[0]["amount"], round(100 * 141.18, 2))
        self.assertEqual(placed[0]["limit_source"], "instrument")

    # Policy on refuses the sell when fresh bid is unavailable.
    def test_policy_true_sell_order_refusal_skips_place(self):
        placed = []
        self._patch("_fresh_quote_of",
                    lambda ctx, sym: {"bid1": None, "ask1": 141.3,
                                      "last_price": 141.3, "mid": None,
                                      "at": T0})
        self._patch("_place",
                    lambda ctx, sig: (placed.append(sig) or True, "ok"))
        sig = {"symbol": SYM, "side": "sell", "kind": "stop_loss",
               "short_code": "SL300489", "price": 138.98, "qty": 100,
               "amount": 13898.0}
        summary = {"skipped": [], "placed": []}
        cctx = FakeContext(detail={"UpStopPrice": 160.0, "DownStopPrice": 100.0})
        mod._run_round_sell_order(
            cctx, SYM, {"day": DAY, "prev_close": 130.0, "can_use_qty": 100},
            sig, DAY, summary, 138.98)
        self.assertEqual(placed, [])
        self.assertEqual(summary["skipped"][-1]["reason"],
                         "exec_quote_unavailable")
        self.assertEqual(summary["placed"], [])

    def test_tp_requote_under_policy_does_not_refetch(self):
        placed = []
        self._patch("_place",
                    lambda ctx, sig: (placed.append(dict(sig)) or True, "ok"))
        mod.PARAMS.update({
            "signal_codes": {"take_profit": "TP",
                             "take_profit_clear": "TC",
                             "take_profit_requote": "TPR"},
            "tp_requote_max": 2,
            "tp_requote_max_clear": 2,
            "tp_requote_code": "TPR",
            "tp_sell_hit_enabled": False,
        })
        mod._STATE["tp_place"] = {(DAY, "300489"): 1}
        # Calls through _fresh_tick_of are counted on the context; the policy
        # path must fetch exactly once and the requote branch must not refetch.
        cctx = FakeContext(ticks={SYM: _tick(141.30, bid=141.20, ask=141.30,
                                             prev_close=130.0)},
                           detail={"UpStopPrice": 160.0,
                                   "DownStopPrice": 100.0})
        sig = {"symbol": SYM, "side": "sell", "kind": "take_profit",
               "short_code": "TP300489", "price": 139.00, "qty": 100,
               "amount": 13900.0}
        summary = {"skipped": [], "placed": []}
        mod._run_round_sell_order(
            cctx, SYM, {"day": DAY, "prev_close": 130.0, "can_use_qty": 100},
            sig, DAY, summary, 139.00)
        self.assertEqual(len(cctx.calls), 1)
        self.assertEqual(len(placed), 1)
        self.assertEqual(placed[0]["short_code"], "TPR300489")
        self.assertEqual(placed[0]["requote"], 1)
        # Pure line TP kept its own limit price (not bid-refreshed again).
        self.assertEqual(placed[0]["price"], 139.00)

    def test_buy_place_final_recheck_after_retry_gate(self):
        self._patch("_bucket_view",
                    lambda *a, **k: {"industry_known": True,
                                     "cluster_set": True})
        sizing_calls = []

        # Fake sizing helper records calls and preserves qty.
        def fake_sizing(ctx, positions, intent, pending, kind=None):
            sizing_calls.append(1)
            return ctx.get("signal_amount"), "", ""
        self._patch("sizing_cap", fake_sizing)
        self._patch("_buy_retry_gate", lambda *a, **k: None)
        self._patch("_open_buys_record", lambda *a, **k: None)
        self._patch("_buy_retry_record", lambda *a, **k: None)
        placed = []
        self._patch("_place",
                    lambda ctx, sig: (placed.append(dict(sig)) or True, "ok"))
        self._patch("_fresh_quote_of",
                    lambda ctx, sym: _quote(9.20, 9.22, last=9.30))
        mod.PARAMS.update({
            "buy_confirm_monotonic_enabled": True,
            "order_amount_cap": 0.0, "zero_amount": 0.0,
            "min_cash_reserve": 0.0,
        })
        sig = {"side": "buy", "kind": "dragon", "symbol": SYM,
               "short_code": "DR300489", "price": 9.0, "qty": 100,
               "amount": 900.0}
        base_ctx = {"last_price": 9.0, "available_cash": 920.0,
                    "total_asset": 100000.0, "signal_amount": 900.0}

        # Final exec price 9.24 -> amount 924 > usable cash 920: skip, no place,
        # no pending row, episode not cleared, no extra sizing.
        mod._STATE["buy_seen"][SYM] = [T0, T0 + 70]
        mod._STATE["buy_intent"][SYM] = "new"
        mod._STATE["buy_amounts"] = {}
        pending = []
        summary = {"skipped": [], "placed": []}
        mod._run_round_buy_place(
            None, SYM, dict(base_ctx), dict(sig), "DR300489", 9.0, DAY,
            summary, [], {}, pending, 920.0, 100000.0, "add", False)
        self.assertEqual(placed, [])
        self.assertEqual(pending, [])
        self.assertEqual(summary["skipped"][-1]["reason"], "exec_cash_cap")
        self.assertIn(SYM, mod._STATE["buy_seen"])
        self.assertEqual(len(sizing_calls), 1)

        # Amount cap 910: initial 900 passes, final 924 fails.
        mod.PARAMS["order_amount_cap"] = 910.0
        summary2 = {"skipped": [], "placed": []}
        mod._run_round_buy_place(
            None, SYM, dict(base_ctx, available_cash=100000.0), dict(sig),
            "DR300489", 9.0, DAY, summary2, [], {}, pending,
            100000.0, 100000.0, "add", False)
        self.assertEqual(placed, [])
        self.assertEqual(summary2["skipped"][-1]["reason"],
                         "exec_amount_cap")
        self.assertEqual(len(sizing_calls), 2)

        # Unlimited cap/cash: final price/amount drive placed, pending, ledger.
        mod.PARAMS["order_amount_cap"] = 0.0
        summary3 = {"skipped": [], "placed": []}
        cash = mod._run_round_buy_place(
            None, SYM, dict(base_ctx, available_cash=100000.0), dict(sig),
            "DR300489", 9.0, DAY, summary3, [], {}, pending,
            100000.0, 100000.0, "add", False)
        self.assertEqual(len(placed), 1)
        self.assertEqual(placed[0]["price"], 9.24)
        self.assertEqual(placed[0]["amount"], 924.0)
        self.assertEqual(placed[0]["signal_price"], 9.0)
        self.assertEqual(placed[0]["qty"], 100)
        self.assertEqual(pending[0]["price"], 9.24)
        self.assertEqual(pending[0]["qty"], 100.0)
        self.assertEqual(mod._STATE["buy_amounts"][(DAY, SYM)], 924.0)
        self.assertEqual(cash, 100000.0 - 924.0)
        self.assertNotIn(SYM, mod._STATE["buy_seen"])
        self.assertEqual(len(sizing_calls), 3)

    # T-level buy final recheck skips on cash/amount-cap overflow.
    def test_t_action_buy_rechecks_cash_and_amount_cap(self):
        placed = []
        self._patch("_place",
                    lambda ctx, sig: (placed.append(dict(sig)) or True, "ok"))
        cctx = FakeContext(
            ticks={SYM: _tick(9.0, bid=9.18, ask=9.20, prev_close=9.0)},
            detail={"UpStopPrice": 12.0, "DownStopPrice": 5.0})
        mod.PARAMS["order_amount_cap"] = 0.0
        t_actions = {"open": 0, "balance": 0, "cancel": 0, "close": 0,
                     "hold": 0}
        t_skips = {}
        summary = {"placed": [], "skipped": [], "cancelled": []}
        act = {"action": "open_leg", "side": "buy", "qty": 100,
               "short_code": "TO1"}
        mod._apply_t_action(cctx, act, None, SYM, DAY, summary, t_actions,
                            t_skips, cash=920.0, total=100000.0)
        # ask 9.20 + 0.02 = 9.22 -> amount 922 > usable cash 920.
        self.assertEqual(placed, [])
        self.assertEqual(t_skips.get("exec_cash_cap"), 1)
        self.assertEqual(t_actions["open"], 0)
        # amount cap 910 -> exec_amount_cap.
        t_skips.clear()
        mod.PARAMS["order_amount_cap"] = 910.0
        mod._apply_t_action(cctx, act, None, SYM, DAY, summary, t_actions,
                            t_skips, cash=100000.0, total=100000.0)
        self.assertEqual(placed, [])
        self.assertEqual(t_skips.get("exec_amount_cap"), 1)

    # T-level open/balance/close all consume the policy exec price.
    def test_t_action_all_three_kinds_use_policy(self):
        placed = []
        self._patch("_place",
                    lambda ctx, sig: (placed.append(dict(sig)) or True, "ok"))
        cctx = FakeContext(
            ticks={SYM: _tick(9.0, bid=9.18, ask=9.20, prev_close=9.0)},
            detail={"UpStopPrice": 12.0, "DownStopPrice": 5.0})
        mod.PARAMS["order_amount_cap"] = 0.0
        mod.PARAMS["tp_sell_hit_enabled"] = True
        t_actions = {"open": 0, "balance": 0, "cancel": 0, "close": 0,
                     "hold": 0}
        t_skips = {}
        summary = {"placed": [], "skipped": [], "cancelled": []}
        ctx = {"day": DAY, "prev_close": 9.0}
        cases = (
            ({"action": "open_leg", "side": "buy", "qty": 100,
              "short_code": "TO2"}, "open", 9.22),
            ({"action": "balance_leg", "side": "sell", "qty": 100,
              "short_code": "TB2"}, "balance", 9.16),
            ({"action": "close_out", "side": "sell", "qty": 100,
              "short_code": "TC2", "detail": {"close_order": True}},
             "close", 9.16),
        )
        for act, kind, want in cases:
            mod._STATE["sent"] = set()
            mod._apply_t_action(cctx, act, None, SYM, DAY, summary,
                                t_actions, t_skips, cash=100000.0,
                                total=100000.0)
            got = placed[-1]
            self.assertEqual(got["price"], want, kind)
            self.assertEqual(t_actions[kind], 1)
            self.assertEqual(got["amount"], round(100 * want, 2))
            self.assertEqual(ctx["day"], DAY)


# Remark source-price locks for _place and the cloud parser.
class ExecPriceRemarkTest(_Base):
    def _place_remark(self, signal, exact):
        calls = []
        self._patch_attr("_fn", lambda key: (
            (lambda *a: calls.append(a)) if key == "passorder" else None))
        self._patch_attr("_account", lambda: "8001")
        self._patch_attr("_trade_session_ok", lambda moment=None: (True, ""))
        mod.PARAMS.update({
            # WQ1: short-code prefix and permit kind must agree; builtin buy must be enabled.
            "signal_codes": {"pullback_buy": "PB"},
            "builtin_rules": ["pullback_buy"],
            "op_type_buy": 23, "op_type_sell": 24,
            "price_type_limit": 11, "order_type": 1101,
            "signal_price_exact_enabled": exact,
            "remark_probe_enabled": False,
            "account": "8001",
        })
        mod._STATE["live"] = {"day": DAY}
        # [QMT-PASSORDER-ADMISSION] Issue a real one-shot permit via the trusted
        # internal caller sentinel; do not forge fields. Original assertions stay.
        mod._issue_permit("builtin", mod._PERMIT_CALLER["builtin"],
                          DAY, "8001", signal, kind="pullback_buy")
        ok, why = mod._place(None, signal)
        self.assertTrue(ok, why)
        self.assertEqual(len(calls), 1)
        args = calls[0]
        return args[5], args[9]

    def _patch_attr(self, name, value):
        old = getattr(mod, name)
        setattr(mod, name, value)

        def restore():
            setattr(mod, name, old)
        self.addCleanup(restore)

    def test_remark_uses_signal_price_and_cloud_parser_reads_it(self):
        sig = {"symbol": "600519.SH", "side": "buy", "price": 9.24,
               "signal_price": 9.0, "qty": 100, "amount": 924.0,
               "short_code": "PB600519"}
        sent_px, remark = self._place_remark(dict(sig), True)
        self.assertEqual(sent_px, 9.24)  # passorder uses exec_limit
        self.assertIn("-p900-", remark)
        self.assertEqual(lex.sig_price_from_remark(remark), 9.0)
        # Cloud uplink parses the same p<> segment (unchanged parser).
        import report_uplink as up  # noqa: E402
        self.assertEqual(up._remark_sig_price(remark), 9.0)
        # Exact switch off -> byte-identical legacy remark, no p segment.
        mod._STATE["ops"] = []
        sent_px2, remark2 = self._place_remark(dict(sig), False)
        self.assertEqual(sent_px2, 9.24)
        self.assertEqual(remark2, lex.build_remark("PB600519"))
        self.assertNotIn("-p", remark2)
        # Legacy signal without signal_price falls back to its own price.
        mod._STATE["ops"] = []
        legacy = {"symbol": "600519.SH", "side": "buy", "price": 9.24,
                  "qty": 100, "amount": 924.0, "short_code": "PB600519"}
        sent_px3, remark3 = self._place_remark(legacy, True)
        self.assertEqual(sent_px3, 9.24)
        self.assertEqual(lex.sig_price_from_remark(remark3), 9.24)

    # Remark source anchors and single-return lock.
    def test_place_remark_source_anchors_single_return_and_version(self):
        src = _source()
        body = src[src.index("def _place("):]
        body = body[:body.index("\ndef ", 1)]
        self.assertIn('signal["signal_price"]', body)
        self.assertIn('if signal.get("signal_price") is not None', body)
        self.assertIn('else signal["price"]', body)
        lex_src = open(os.path.join(GATEWAY, "local_executor.py"),
                       encoding="utf-8").read()
        br = lex_src[lex_src.index("def build_remark("):]
        br = br[:br.index("\ndef ", 1)]
        self.assertEqual(
            sum(1 for ln in br.splitlines()
                if ln.strip().startswith("return ")), 1)
        self.assertEqual(br.count("STRATEGY_VERSION"), 1)


class ExecPriceSourceAndReplayTest(_Base):
    def test_source_anchors_and_negative_locks(self):
        src = _source()
        self.assertIn("def _fresh_quote_of(", src)
        self.assertIn("def _exec_price_at_placement(", src)
        self.assertIn("def _fresh_tick_of(", src)
        # Policy wiring keeps the legacy call and shared refusal token.
        self.assertIn(
            "signal, _ok, _why = _apply_sell_price_refresh(ContextInfo, "
            "symbol, signal, ctx)", src)
        self.assertIn("if not _ok:", src)
        # signal_price is frozen before price/amount are written.
        helper = src[src.index("def _exec_price_at_placement("):]
        helper = helper[:helper.index("\ndef _tick_of(")]
        self.assertLess(helper.index('out["signal_price"] = out.get("price")'),
                        helper.index('out["price"] = float(exec_px)'))
        # Bid/ask are read before any last_price diagnostic; missing bid/ask
        # returns before any price assignment.
        self.assertLess(helper.index('bid = _to_float(fresh.get("bid1")'),
                        helper.index('last = _to_float(fresh.get("last_price")'))
        self.assertIn('if (bid is None or ask is None', helper)
        # Buy final recheck sits after the retry gate and before _place.
        buy_fn = src[src.index("def _run_round_buy_place("):]
        buy_fn = buy_fn[:buy_fn.index("\ndef ")]
        self.assertLess(buy_fn.index("_buy_retry_gate("),
                        buy_fn.index("_fresh_quote_of(ContextInfo, symbol)"))
        self.assertLess(buy_fn.index("_fresh_quote_of(ContextInfo, symbol)"),
                        buy_fn.index("ok, why = _place(ContextInfo, signal)"))
        # T leg fresh tick precedes _place(ContextInfo, sig).
        self.assertLess(src.index("_fresh = _fresh_tick_of(ContextInfo, symbol)"),
                        src.index("ok, why = _place(ContextInfo, sig)"))
        # Existing confirmation/legacy anchors untouched.
        self.assertIn("def _confirm_sell(day, symbol, kind, now, last, "
                      "rebound=True):", src)
        self.assertEqual(src.count("_confirm_sell("), 6)  # def + 5 calls
        self.assertNotIn("_legacy_position", src[
            src.index("def _confirm_sell("):src.index("def _sell_obs_clear(")])
        # Carrier source stays pure ASCII, no new imports, no network.
        self.assertTrue(all(ord(ch) < 128 for ch in src))
        self.assertNotIn("urllib", src)
        self.assertNotIn("requests", src)
        # _clamp_sell_price still wins after policy price calculation.
        sell_fn = src[src.index("def _run_round_sell_order("):]
        sell_fn = sell_fn[:sell_fn.index("\ndef ")]
        self.assertLess(sell_fn.index("_exec_price_at_placement("),
                        sell_fn.index("_clamp_sell_price("))

    def test_replay_fixed_quotes(self):
        # 12-23 300489 sell: 138.98 -> bid 141.20/ask 141.30 => 141.18.
        sig = {"symbol": SYM, "side": "sell", "price": 138.98, "qty": 100,
               "amount": 13898.0, "short_code": "SL300489"}
        out, ok, why = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "stop_loss", sig,
            {"day": "20261223", "prev_close": 130.0},
            _quote(141.20, 141.30, last=141.30))
        self.assertTrue(ok, why)
        self.assertAlmostEqual(out["price"], 141.18, places=2)
        # 12-25 300489 sell: 128.90 -> quote 128.96/129.00 => bid anchor.
        mod._STATE["exec_mid_seen"] = {}
        sig2 = {"symbol": SYM, "side": "sell", "price": 128.90, "qty": 100,
                "amount": 12890.0, "short_code": "SL300489"}
        out2, ok2, why2 = mod._exec_price_at_placement(
            mod.PARAMS, SYM, "sell", "stop_loss", sig2,
            {"day": DAY, "prev_close": 120.0},
            _quote(128.96, 129.00, last=129.00))
        self.assertTrue(ok2, why2)
        self.assertEqual(out2["price"], 128.94)
        # 12-25 600721 buy: 9.22 -> quote 9.16/9.17 => ask + 2 ticks = 9.19,
        # not worse than the decision limit 9.22.
        mod._STATE["exec_mid_seen"] = {}
        sig3 = {"symbol": "600721.SH", "side": "buy", "price": 9.22,
                "qty": 100, "amount": 922.0, "short_code": "NS600721"}
        out3, ok3, why3 = mod._exec_price_at_placement(
            mod.PARAMS, "600721.SH", "buy", "new", sig3,
            {"day": DAY, "prev_close": 9.0},
            _quote(9.16, 9.17, last=9.17))
        self.assertTrue(ok3, why3)
        self.assertEqual(out3["price"], 9.19)
        self.assertLessEqual(out3["price"], 9.22)
        self.assertEqual(out3["signal_price"], 9.22)
        # Waiting in a confirmation window is not reset by recalculation.
        self.assertEqual(mod._STATE["sell_obs"], {})
        self.assertEqual(mod._STATE["buy_seen"], {})


if __name__ == "__main__":
    unittest.main(verbosity=2)
