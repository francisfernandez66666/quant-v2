# test_exec_legs_wiring_20270101.py -- production wiring locks for WP3/4/5 and WQ1.
# Pure ASCII. Uses the real sandbox artifact for hook/order-chain tests so a
# helper that exists but is never called (or a ctx flag never set) fails here.
import copy
import json
import os
import sys
import tempfile
import unittest

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
SRC = os.path.join(GW_DIR, "qmt_internal_strategy.py")
PARAMS_JSON = os.path.join(GW_DIR, "local_executor_params.json")
sys.path.insert(0, os.path.join(GW_DIR, "tests"))
sys.path.insert(0, GW_DIR)

from test_internal_strategy_sandbox import build_sandbox, load_module  # noqa: E402

_TMP = tempfile.mkdtemp(prefix="qmt-exec-wiring-")
_RC, _OUT, _ART = build_sandbox(_TMP)
if _RC != 0:
    raise RuntimeError("sandbox build failed: " + _OUT[-800:])


def _load():
    return load_module(_ART, "qmt_exec_wiring_artifact")


def _bars():
    return [
        {"date": "20261224", "high": 10.05, "low": 10.00, "close": 10.02},
        {"date": "20261225", "high": 10.04, "low": 10.00, "close": 10.01},
        {"date": "20261228", "high": 10.05, "low": 10.00, "close": 10.03},
        {"date": "20261229", "high": 10.04, "low": 10.00, "close": 10.02},
        {"date": "20261230", "high": 10.04, "low": 10.00, "close": 10.02},
        {"date": "20261231", "high": 10.10, "low": 10.02, "close": 10.08},
    ]


class _Ctx(object):
    def __init__(self, tick=None, detail=None):
        self.tick = tick or {}
        self.detail = detail or {}
        self.calls = 0

    def get_full_tick(self, codes):
        self.calls += 1
        return {c: dict(self.tick) for c in codes}

    def get_instrument_detail(self, code):
        return self.detail


def _raw_tick(last=10.08, bid=10.08, ask=10.09, high=10.10, low=10.02, prev=10.0):
    return {"lastPrice": last, "lastClose": prev, "open": prev,
            "high": high, "low": low, "volume": 1000.0, "amount": last * 1000.0,
            "bidPrice": [bid], "askPrice": [ask], "time": 1796000000}


# Idle-exit production hook: arm -> stage1 trigger and counter-backed stage2 promotion.
class IdleExitHookWiringTest(unittest.TestCase):
    def setUp(self):
        self.m = _load()
        self.m.PARAMS = copy.deepcopy(
            json.load(open(PARAMS_JSON, encoding="utf-8"))["params"])
        self.m.PARAMS["idle_exit_cfg"] = dict(self.m.PARAMS.get("idle_exit_cfg") or {})
        self.m.PARAMS["idle_exit_cfg"]["enabled"] = True
        self.m._STATE = dict(self.m._STATE)
        self.m._STATE["sent"] = set()
        self.m._STATE["sell_obs"] = {}
        self.m._STATE["buy_seen"] = {}
        self.m._STATE["buy_intents"] = set()
        self.m._STATE["live"] = {"day": "20261231", "shorts": set(),
                                 "sides": {}, "sell_syms": set(),
                                 "buy_syms": set(), "at": 0.0}
        self.m._STATE["idle_exit"] = {}
        self.m._STATE["sig_last"] = {}
        self.m._STATE["short_side"] = {}
        self.m._STATE["acct"] = "8001"
        self.m._STATE["acct_ok"] = True
        self.m._counter_rows = lambda t: []
        self.m._log = lambda *a: None
        self.m._warn_once = lambda *a: None
        self.m.now_cn = lambda: None
        self.m.day_key = lambda dt: "20261231"
        self.m._now_ts = lambda: 1796000000.0

    def _ctx(self, ep):
        return {
            "symbol": "000513.SZ", "day": "20261231", "now_ts": 1796000000.0,
            "tp_manual": False, "tp_manual_lock": False,
            "tp_manual_lock_known": True, "idle_hold_sessions": 6,
            "idle_calendar_complete": True, "idle_exit_episode": ep,
            "up_stop": 11.00, "down_stop": 9.00, "protective_cost": 10.0,
            "last_price": 10.08, "idle_dated_bars": _bars(),
            "position_qty": 1000.0, "can_use_qty": 1000.0,
            "capabilities": {}, "hhmm": "1000",
        }

    def _J(self, orders=None, can_use=1000.0, qty=1000.0):
        return {
            "day": "20261231", "orders": list(orders or []),
            "positions": {"000513.SZ": {"qty": qty, "can_use": can_use,
                                         "qty_known": True, "can_use_known": True}},
            "summary": {"skipped": [], "placed": []},
        }

    # Arm once, then fire stage1 on target hit with the effective-clear ctx flag set.
    def test_hook_arms_then_emits_stage1_and_sets_effective_clear(self):
        ep = {"episode_id": "u:000513:20261224", "known": True, "stage": 0,
              "stage1_target_qty": None, "stage1_filled_qty": 0.0,
              "stage1_attempt": 0}
        c = _Ctx(_raw_tick())
        ctx = self._ctx(ep)
        J = self._J()
        sigs = []
        hit = self.m._idle_exit_hook(c, J, "000513.SZ", ctx, sigs, False, False,
                                     J["summary"], 1796000000.0)
        self.assertFalse(hit)
        self.assertEqual(sigs, [])
        st = self.m._STATE["idle_exit"][("20261231", "000513.SZ")]
        self.assertEqual(st["stage"], 0)
        self.assertIsNotNone(st.get("armed_at"))
        # Second round: bid at the frozen target triggers Stage 1.
        ctx2 = self._ctx(ep)
        J2 = self._J()
        sigs2 = []
        hit2 = self.m._idle_exit_hook(c, J2, "000513.SZ", ctx2, sigs2, False,
                                      False, J2["summary"], 1796000060.0)
        self.assertTrue(hit2)
        self.assertTrue(ctx2.get("_idle_effective_clear"))
        self.assertEqual(len(sigs2), 1)
        sig, mode = sigs2[0]
        self.assertEqual(mode, "live")
        self.assertEqual(sig["kind"], "idle_exit")
        self.assertEqual(sig["side"], "sell")
        self.assertEqual(sig["short_code"], "IX101000513")
        self.assertEqual(sig["qty"], 500)

    # Completed stage1 counter facts promote the episode to stage2 (never a second half).
    def test_hook_promotes_to_stage2_after_stage1_filled(self):
        ep = {"episode_id": "u:000513:20261224", "known": True, "stage": 1,
              "stage1_target_qty": 500.0, "stage1_filled_qty": 0.0,
              "stage1_attempt": 1}
        self.m._STATE["idle_exit"][("20261231", "000513.SZ")] = {
            "stage": 1, "target": 10.08, "armed_at": 1.0, "attempt": 1,
            "peak": 10.30, "stage1_target_qty": 500.0,
            "stage1_filled_qty": 0.0, "stage1_inflight_qty": 0.0,
        }
        orders = [{"symbol": "000513.SZ", "short_code": "IX101000513",
                   "qty": 500.0, "traded": 500.0, "terminal": True,
                   "status": "filled"}]
        c = _Ctx(_raw_tick(last=10.10, bid=10.10, ask=10.11, high=10.10))
        ctx = self._ctx(ep)
        ctx["last_price"] = 10.10
        J = self._J(orders=orders, can_use=500.0, qty=500.0)
        sigs = []
        hit = self.m._idle_exit_hook(c, J, "000513.SZ", ctx, sigs, False, False,
                                     J["summary"], 1796003600.0)
        self.assertTrue(hit)
        self.assertEqual(len(sigs), 1)
        sig = sigs[0][0]
        self.assertEqual(sig["idle_stage"], 2)
        self.assertEqual(sig["short_code"], "IX202000513")
        self.assertEqual(sig["qty"], 500)

    def test_hook_abstains_when_episode_unknown(self):
        ctx = self._ctx({"known": False, "stage": 0})
        J = self._J()
        sigs = []
        out = self.m._idle_exit_hook(_Ctx(_raw_tick()), J, "000513.SZ", ctx,
                                     sigs, False, False, J["summary"], 1.0)
        self.assertFalse(out)
        self.assertEqual(sigs, [])
        self.assertEqual(J["summary"]["skipped"][-1]["reason"],
                         "idle_episode_unknown")


# Idle sell exits use the unified exec-price helper even with global policy off.
class IdleSellRoutingTest(unittest.TestCase):
    def setUp(self):
        self.m = _load()
        self.m.PARAMS = copy.deepcopy(
            json.load(open(PARAMS_JSON, encoding="utf-8"))["params"])
        self.m.PARAMS["exec_price_policy_enabled"] = False
        self.m.PARAMS["idle_exit_cfg"] = dict(self.m.PARAMS.get("idle_exit_cfg") or {})
        self.m.PARAMS["idle_exit_cfg"]["enabled"] = True
        self.m._STATE["ops"] = []

    # Fresh bid and frozen cost drive one tick-rounded sell limit, never a stale price.
    def test_idle_sell_routes_through_exec_helper_without_global_policy(self):
        calls = []
        placed = []
        self.m._fresh_quote_of = lambda ci, sym: (
            calls.append(sym) or {
                "bid1": 141.20, "ask1": 141.30, "last_price": 141.30,
                "mid": 141.25, "at": 1000.0, "market_tick_at": 1000000.0,
                "quote_observed_at": 1000.0, "high": 141.3, "low": 140.0,
                "prev_close": 140.0})
        self.m._place = lambda ci, sig: (placed.append(dict(sig)) or True, "ok")
        self.m._issue_permit = lambda *a, **k: None
        self.m._admit_account = lambda: "8001"
        sig = {"symbol": "300489.SZ", "side": "sell", "kind": "idle_exit",
               "short_code": "IX100300489", "price": 132.0, "qty": 100,
               "amount": 13200.0, "signal_price": 132.0}
        ctx = {"day": "20261231", "prev_close": 140.0, "can_use_qty": 100,
               "protective_cost": 130.0, "up_stop": 160.0, "down_stop": 100.0}
        summary = {"skipped": [], "placed": []}
        c = _Ctx(detail={"UpStopPrice": 160.0, "DownStopPrice": 100.0})
        self.m._run_round_sell_order(c, "300489.SZ", ctx, sig, "20261231",
                                     summary, 132.0)
        self.assertEqual(calls, ["300489.SZ"])
        self.assertEqual(len(placed), 1)
        self.assertEqual(placed[0]["price"], 141.20)
        self.assertEqual(placed[0]["signal_price"], 132.0)
        self.assertEqual(placed[0]["amount"], round(100 * 141.20, 2))

    # Cost above the upper board band is an infeasible idle sell, not a silent clamp.
    def test_idle_sell_rejects_cost_above_board_cap(self):
        placed = []
        self.m._fresh_quote_of = lambda ci, sym: {
            "bid1": 141.20, "ask1": 141.30, "last_price": 141.30,
            "mid": 141.25, "at": 1000.0, "market_tick_at": 1000000.0,
            "quote_observed_at": 1000.0}
        self.m._place = lambda ci, sig: (placed.append(dict(sig)) or True, "ok")
        self.m._issue_permit = lambda *a, **k: None
        self.m._admit_account = lambda: "8001"
        sig = {"symbol": "300489.SZ", "side": "sell", "kind": "idle_exit",
               "short_code": "IX100300489", "price": 161.0, "qty": 100,
               "amount": 16100.0, "signal_price": 161.0}
        ctx = {"day": "20261231", "prev_close": 140.0, "can_use_qty": 100,
               "protective_cost": 165.0, "up_stop": 160.0, "down_stop": 100.0}
        summary = {"skipped": [], "placed": []}
        c = _Ctx(detail={"UpStopPrice": 160.0, "DownStopPrice": 100.0})
        self.m._run_round_sell_order(c, "300489.SZ", ctx, sig, "20261231",
                                     summary, 161.0)
        self.assertEqual(placed, [])
        self.assertEqual(summary["skipped"][-1]["reason"],
                         "idle_exit_price_unproven")


# VWAP-fill + global exec policy: freeze decision_target and recheck post-price risk.
class VwapFillCombinedTest(unittest.TestCase):
    def setUp(self):
        self.m = _load()
        self.m.PARAMS = copy.deepcopy(
            json.load(open(PARAMS_JSON, encoding="utf-8"))["params"])
        self.m.PARAMS.update({
            "exec_price_policy_enabled": True,
            "entry_price_mode": "vwap_pullback",
            "vwap_pullback_pct": 0.0,
            "vwap_fill_cfg": {"enabled": True, "chase_cap_pct": 0.3,
                              "quote_max_age_ms": 3000, "price_mode": "ask1"},
            "max_signal_vwap_premium_pct": 5.0,
            "buy_confirm_monotonic_enabled": True,
        })
        self.m._STATE = dict(self.m._STATE)
        self.m._STATE["buy_seen"] = {}
        self.m._STATE["buy_intent"] = {}
        self.m._STATE["buy_amounts"] = {}
        self.m._STATE["sent"] = set()
        self.m.PARAMS["order_amount_cap"] = 0.0
        self.m.PARAMS["zero_amount"] = 0.0
        self.m.PARAMS["min_cash_reserve"] = 0.0
        self.m.PARAMS["min_open_lots"] = 0.0
        self.m.PARAMS["min_order_amount"] = 0.0
        self.m.PARAMS["lot_size"] = 100

    def test_vwap_fill_with_global_policy_sets_decision_target_and_rechecks_risk(self):
        placed = []
        sizing_calls = []

        def fake_sizing(ctx, positions, intent, pending, kind=None):
            sizing_calls.append(ctx.get("last_price"))
            cap = 9000.0 if len(sizing_calls) == 1 else 1000.0
            return cap, "", ""

        # Install stubs for bucket/sizing/retry and capture the final placement.
        self.m.sizing_cap = fake_sizing
        self.m._bucket_view = lambda *a, **k: {"industry_known": True,
                                               "cluster_set": True}
        self.m._buy_retry_gate = lambda *a, **k: None
        self.m._open_buys_record = lambda *a, **k: None
        self.m._buy_retry_record = lambda *a, **k: None
        self.m._place = lambda ci, sig: (placed.append(dict(sig)) or True, "ok")
        self.m._fresh_quote_of = lambda ci, sym: {
            "bid1": 9.00, "ask1": 9.02, "last_price": 9.01, "mid": 9.01,
            "volume": 1000.0, "amount": 9010.0,
            "at": 1000.0, "market_tick_at": 1000000.0, "quote_observed_at": 1000.0,
            "high": 9.1, "low": 8.9, "prev_close": 9.0}
        sig = {"side": "buy", "kind": "dragon", "symbol": "000513.SZ",
               "short_code": "D000513", "price": 9.0, "qty": 1000,
               "amount": 9000.0, "signal_price": 9.0}
        ctx = {"day": "20261231", "last_price": 9.0, "available_cash": 500000.0,
               "total_asset": 500000.0, "prev_close": 9.0,
               "up_stop": 9.9, "down_stop": 8.1, "hhmm": "1000"}
        summary = {"skipped": [], "placed": []}
        pending = []
        self.m._run_round_buy_place(
            None, "000513.SZ", ctx, dict(sig), "D000513", 9.0, "20261231",
            summary, [], {}, pending, 500000.0, 500000.0, "new", True)
        self.assertEqual(placed, [])
        self.assertEqual(summary["skipped"][-1]["reason"], "vwap_fill_risk_cap")
        self.assertEqual(len(sizing_calls), 2)
        # With a sufficient final risk cap the order is placed at the bounded price.
        sizing_calls[:] = []
        self.m.sizing_cap = lambda c, p, i, pe, k=None: (
            sizing_calls.append(c.get("last_price")) or (9000.0, "", ""))
        summary2 = {"skipped": [], "placed": []}
        self.m._run_round_buy_place(
            None, "000513.SZ", ctx, dict(sig), "D000513", 9.0, "20261231",
            summary2, [], {}, pending, 500000.0, 500000.0, "new", True)
        self.assertEqual(len(placed), 1)
        self.assertLessEqual(placed[0]["price"], 9.03)
        self.assertGreaterEqual(placed[0]["price"], 9.02)
        self.assertEqual(placed[0]["signal_price"], 9.0)
        self.assertGreaterEqual(len(sizing_calls), 2)


# Signal heat refill: re-run the rule on fresh ctx and drop identity mismatches.
class SignalHeatRefillTest(unittest.TestCase):
    def setUp(self):
        self.m = _load()
        self.m.PARAMS = copy.deepcopy(
            json.load(open(PARAMS_JSON, encoding="utf-8"))["params"])
        self.m.PARAMS["signal_heat_cfg"] = {
            "enabled": True, "ttl_sec": 300, "max_codes": 20,
            "max_attempts_per_round": 3, "retry_cooldown_sec": 30,
            "max_gen_gap": 1}
        self.m._STATE = dict(self.m._STATE)
        self.m._STATE["sent"] = set()
        self.m._STATE["live"] = {"day": "20261231", "shorts": set()}
        self.m._STATE["signal_heat"] = {}
        self.m._log = lambda *a: None
        self.m._warn_once = lambda *a: None

    def test_refill_reruns_rule_on_fresh_context_and_drops_mismatch(self):
        hits = {"call": 0, "buy_sigs": []}

        def rule(params, ctx):
            hits["call"] += 1
            return {"kind": "dragon", "side": "buy", "symbol": "000513.SZ",
                    "short_code": "D000513", "price": 10.05, "signal_price": 10.05,
                    "qty": 100, "rule_id": "fac_1", "amount": 1005.0}

        # Register the fresh rule and stub counter/risk reads for the refill path.
        self.m._PORTED_RULES = {"dragon": (rule, "test")}
        self.m._live_orders = lambda: ([], True)
        self.m._positions = lambda: {}
        self.m._cash = lambda: 100000.0
        self.m._account_total_asset = lambda: 100000.0
        self.m._reconcile_session_intents = lambda *a: None
        self.m._open_buys_roll = lambda *a: None
        self.m._open_buys_settle = lambda *a: None
        self.m._run_round_risk_prepare = lambda pos, total, cash, moment, summary: (
            cash, [{"symbol": "000513.SZ", "side": "buy"}], "20261231", 0.0,
            True, None, False, 0)
        self.m._pending_buy_rows = lambda orders: []
        self.m._ops_budget_used = lambda: 0
        self.m._run_round_ctx_prep = lambda ci, sym, moment, orders, positions, cash, day: (
            {"symbol": sym, "day": day, "fresh_marker": 1}, None, 0.0)
        self.m._bare = lambda s: str(s or "").split(".")[0]
        self.m._go_admitted = lambda kind, rule_id="": True

        def fake_buy(ci, sym, ctx, sig, mode, day, now_ts, summary, positions,
                     deals, loss_ok, day_loss, day_loss_limit, emergency, total,
                     cash, held_symbols, orders, pending_rows, sell_only_set,
                     counter_codes):
            hits["buy_sigs"].append(dict(sig))
            self.m._STATE["sent"].add((day, sym, sig["short_code"]))
            return cash - sig["amount"]

        self.m._run_round_buy_signal = fake_buy
        self.m._STATE["signal_heat"][("20261231", "000513.SZ")] = {
            "day": "20261231", "symbol": "000513.SZ", "short": "D000513",
            "kind": "dragon", "rule_id": "fac_1", "intent": "new",
            "decision_target": 9.50, "signal_price": 9.50,
            "at": 1796000000.0, "gen": 1, "score": 1.0, "rounds": 1,
            "last_try_at": 0.0, "reason": ""}
        J = {"day": "20261231", "moment": None,
             "summary": {"skipped": [], "placed": []}}
        self.m._signal_heat_fill(None, J, ["oid1"], 1796000010.0, 1)
        self.assertEqual(hits["call"], 1)
        self.assertEqual(len(hits["buy_sigs"]), 1)
        # Fresh rule price is used, never the cached old decision_target.
        self.assertEqual(hits["buy_sigs"][0]["price"], 10.05)
        self.assertNotIn(("20261231", "000513.SZ"),
                         self.m._STATE["signal_heat"])

        # Rule identity mismatch drops the candidate with zero buy calls.
        def wrong_rule(params, ctx):
            return {"kind": "dragon", "side": "buy", "symbol": "000513.SZ",
                    "short_code": "D000513", "price": 10.05, "rule_id": "fac_2",
                    "qty": 100, "amount": 1005.0}

        self.m._PORTED_RULES = {"dragon": (wrong_rule, "test")}
        self.m._STATE["signal_heat"][("20261231", "000513.SZ")] = {
            "day": "20261231", "symbol": "000513.SZ", "short": "D000513",
            "kind": "dragon", "rule_id": "fac_1", "intent": "new",
            "decision_target": 9.50, "signal_price": 9.50,
            "at": 1796000000.0, "gen": 1, "score": 1.0, "rounds": 1,
            "last_try_at": 0.0, "reason": ""}
        hits["buy_sigs"].clear()
        self.m._signal_heat_fill(None, J, ["oid2"], 1796000020.0, 1)
        self.assertEqual(hits["buy_sigs"], [])
        self.assertNotIn(("20261231", "000513.SZ"),
                         self.m._STATE["signal_heat"])


# Real local-executor / REST-gateway / gateway-snapshot boundary checks.
class LocalExitAndGatewayValidationTest(unittest.TestCase):
    def test_local_executor_validate_place_signal(self):
        import local_executor as lex
        cases = [
            ({"side": "buy", "qty": 100, "price": 10.0, "amount": 1000.0}, True),
            ({"side": "sell", "qty": 100, "price": 10.0, "amount": 1050.0}, True),
            ({"side": "BOGUS", "qty": 100, "price": 10.0, "amount": 1000.0}, False),
            ({"side": "buy", "qty": True, "price": 10.0, "amount": 10.0}, False),
            ({"side": "buy", "qty": 100.5, "price": 10.0, "amount": 1005.0}, False),
            ({"side": "buy", "qty": 100, "price": float("nan"), "amount": 1000.0}, False),
            ({"side": "buy", "qty": 100, "price": 10.0, "amount": 500.0}, False),
            ({"side": "buy", "qty": 100, "price": 10.0, "amount": float("inf")}, False),
        ]
        for sig, want in cases:
            ok, why = lex.validate_place_signal(sig)
            self.assertEqual(ok, want, (sig, why))

    def test_gateway_rejects_bool_and_fractional_qty(self):
        import gateway
        g = object.__new__(gateway.Gateway)
        g.cfg = {"max_order_amount": 0.0, "max_positions": 0,
                 "allowed_strategies": [], "strict_fields": False}

        class _Store(object):
            def list_positions(self):
                return []
        g.store = _Store()
        base = {"code": "600519.SH", "price": 10.0,
                "signal_id": "buy:600519.SH:dragon:20261231", "side": "\u4e70\u5165",
                "amount": 1000.0}
        for bad_qty in (True, 100.5, float("nan")):
            req = dict(base, qty=bad_qty)
            res = g._validate_order_request(req, {})
            self.assertIsNotNone(res, bad_qty)
            self.assertEqual(res[0], 400)
        self.assertIsNone(g._validate_order_request(dict(base, qty=100), {}))

    # Stale data_ts or identical replayed payload must not advance miss counters.
    def test_gateway_snapshot_stale_and_duplicate_do_not_advance_miss(self):
        import gateway
        g = object.__new__(gateway.Gateway)
        g.cfg = {}
        g._orders_snap = {"by_id": {}, "ts": 0.0,
                          "data_ts": "2026-12-31 10:00:00", "n": 0}
        g._orders_snap_sig = None
        g._order_miss = {}
        g._order_unconfirmed = {}
        res = g._apply_orders_snapshot({
            "synced": True, "data_ts": "2026-12-31 09:59:00",
            "orders": [{"order_id": "O1", "status": "\u5df2\u62a5"}]})
        self.assertEqual(res[1].get("ignored"), "stale")
        res_ok = g._apply_orders_snapshot({
            "synced": True, "data_ts": "2026-12-31 10:00:01", "orders": []})
        self.assertNotIn("ignored", res_ok[1])
        res2 = g._apply_orders_snapshot({
            "synced": True, "data_ts": "2026-12-31 10:00:01", "orders": []})
        self.assertEqual(res2[1].get("ignored"), "duplicate")
        self.assertEqual(g._order_miss, {})


if __name__ == "__main__":
    unittest.main()
