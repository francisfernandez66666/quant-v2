# test_pretrade_single_egress_20261231.py -- WP2 / 485 QMT passorder admission.
# Pure ASCII. Tests the in-process, one-shot, caller-bound capability token and
# exact side fail-closed in _place, without relying on a live broker.
import copy
import importlib.util
import json
import os
import unittest

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
SRC = os.path.join(GW_DIR, "qmt_internal_strategy.py")
PARAMS_JSON = os.path.join(GW_DIR, "local_executor_params.json")


def _load():
    spec = importlib.util.spec_from_file_location("qmt_pretrade_admission", SRC)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


# One-shot capability token and exact-side admission tests for _place.
class PretradeAdmissionTest(unittest.TestCase):
    def setUp(self):
        self.m = _load()
        self.m.PARAMS = copy.deepcopy(json.load(open(PARAMS_JSON, encoding="utf-8"))["params"])
        self.calls = []
        self.m.PARAMS["builtin_rules"] = ["dragon", "n_shape"]
        self.m.PARAMS["rule_arm"] = dict(self.m.PARAMS.get("rule_arm") or {})
        self.m.PARAMS["rule_arm"]["break_down"] = "live"
        self.m.PARAMS["idle_exit_cfg"] = dict(self.m.PARAMS.get("idle_exit_cfg") or {})
        self.m.PARAMS["idle_exit_cfg"]["enabled"] = True
        self.m._STATE["acct"] = "8001"
        self.m._STATE["acct_ok"] = True
        self.m._STATE["ops"] = []
        self.m._STATE["live"] = {"day": "20261231"}
        self.m._fn = lambda name: (lambda *a: self.calls.append(a)) if name == "passorder" else None
        self.m._account = lambda: "8001"
        self.m._trade_session_ok = lambda: (True, "")
        self.m._limit_down_guard = lambda ci, s: (True, "")
        self.m.build_remark = lambda *a: "v277-20261231-" + a[0]
        self.m._log = lambda *a: None
        self.m._now_ts = lambda: 1796000000.0
        self.m.day_key = lambda dt: "20261231"
        self.m.now_cn = lambda: None

    def _sig(self, side="buy", short="DR000513", kind="dragon", rule_id="", price=10.0, qty=100):
        return {"symbol": "000513.SZ", "side": side, "short_code": short,
                "price": price, "qty": qty, "kind": kind, "rule_id": rule_id,
                "signal_price": price, "amount": price * qty}

    def _issue(self, scenario, sig, kind=None, rule_id=""):
        return self.m._issue_permit(scenario, self.m._PERMIT_CALLER[scenario],
                                    "20261231", "8001", sig,
                                    kind=kind or sig.get("kind", ""), rule_id=rule_id)

        # Lock the ordered sequence account < admit < guard < remark < passorder.
    def test_exact_side_and_order(self):
        src = open(SRC, encoding="utf-8").read()
        i_acct = src.index("acct = _account()")
        i_adm = src.index("_verify_permit(signal, acct, _pday)", i_acct)
        i_guard = src.index("_limit_down_guard(ContextInfo, signal)", i_adm)
        i_remark = src.index("remark = build_remark(", i_guard)
        i_po = src.index("po(*shape)", i_remark)
        self.assertLess(i_acct, i_adm)
        self.assertLess(i_adm, i_guard)
        self.assertLess(i_guard, i_remark)
        self.assertLess(i_remark, i_po)
        self.assertIn('signal.get("side") not in ("buy", "sell")',
                      src[src.index("def _verify_permit("):src.index("def _admit_kind_from_short(")])
        self.assertIn('signal.get("side") not in ("buy", "sell")',
                      src[src.index("def _run_round_signal_precheck("):])

    def test_bad_side_rejected_before_passorder(self):
        sig = self._sig(side="BOGUS")
        self._issue("builtin", sig)  # issuer itself refuses bad side
        ok, why = self.m._place(None, sig)
        self.assertFalse(ok)
        self.assertEqual(why, "pretrade_side_invalid")
        self.assertEqual(self.calls, [])

    def test_missing_and_forged_admit_rejected(self):
        sig = self._sig()
        ok, why = self.m._place(None, sig)
        self.assertFalse(ok)
        self.assertEqual(why, "pretrade_missing_admit")
        sig["_admit"] = {"origin": "ported", "kind": "dragon"}
        sig["_permit"] = {"seal": "fake", "scenario": "ported"}
        ok, why = self.m._place(None, sig)
        self.assertFalse(ok)
        self.assertEqual(why, "pretrade_missing_admit")
        self.assertEqual(self.calls, [])

    def test_builtin_buy_and_protective_sell_allowed(self):
        for side, short, kind in (("buy", "DR000513", "dragon"),
                                  ("sell", "SL000513", "stop_loss"),
                                  ("sell", "TP000513", "take_profit")):
            sig = self._sig(side=side, short=short, kind=kind)
            self._issue("builtin", sig, kind=kind)
            ok, why = self.m._place(None, sig)
            self.assertTrue(ok, (kind, why))
            self.assertEqual(len(self.calls), 1)
            self.calls[:] = []

        # Ported buys require _go_admitted; ported sells require live rule arm.
    def test_ported_buy_and_sell_admission(self):
        self.m._go_admitted = lambda kind, rule_id="": kind == "break_down"
        arm = {"break_down": "live"}
        self.m.rule_arm_mode = lambda params, kind: arm.get(kind, "off")
        sig = self._sig(short="BD000513", kind="break_down")
        self._issue("ported", sig, kind="break_down")
        self.assertTrue(self.m._place(None, sig)[0])
        sig2 = self._sig(side="sell", short="BD000513", kind="break_down")
        self._issue("ported", sig2, kind="break_down")
        self.assertTrue(self.m._place(None, sig2)[0])
        sig3 = self._sig(side="sell", short="BD000513", kind="break_down")
        arm["break_down"] = "off"
        self._issue("ported", sig3, kind="break_down")
        self.assertFalse(self.m._place(None, sig3)[0])
        self.assertEqual(len(self.calls), 2)

    def test_t_leg_and_idle_exit_admission(self):
        for scenario, sig, kind in (
            ("t_leg", self._sig(short="t0:T1"), "t_buy_first"),
            ("idle_exit", self._sig(side="sell", short="IX100000513", kind="idle_exit"), "idle_exit"),
        ):
            self._issue(scenario, sig, kind=kind)
            self.assertTrue(self.m._place(None, sig)[0])
        self.assertEqual(len(self.calls), 2)
        # idle_exit disabled => refuse
        self.m.PARAMS["idle_exit_cfg"]["enabled"] = False
        sig = self._sig(side="sell", short="IX100000513", kind="idle_exit")
        self._issue("idle_exit", sig, kind="idle_exit")
        self.assertFalse(self.m._place(None, sig)[0])

    def test_permit_one_shot_and_context_bound(self):
        sig = self._sig()
        p = self._issue("builtin", sig, kind="dragon")
        self.assertIsNotNone(p)
        sig["qty"] = 200  # context mutated after issuance
        ok, why = self.m._place(None, sig)
        self.assertFalse(ok)
        self.assertEqual(why, "pretrade_permit_context_mismatch")
        sig["qty"] = 100
        sig["_permit"] = p
        self.assertTrue(self.m._place(None, sig)[0])
        self.assertEqual(len(self.calls), 1)
        sig["_permit"] = p
        ok, why = self.m._place(None, sig)
        self.assertFalse(ok)
        self.assertEqual(why, "pretrade_permit_reused")
        self.assertEqual(len(self.calls), 1)

    def test_caller_sentinel_required(self):
        sig = self._sig()
        bogus = []
        self.assertIsNone(self.m._issue_permit("builtin", bogus, "20261231", "8001", sig, kind="dragon"))
        self.assertNotIn("_permit", sig)
        ok, why, _sc = self.m._verify_permit(sig, "8001", "20261231")
        self.assertFalse(ok)
        self.assertEqual(why, "pretrade_missing_admit")


if __name__ == "__main__":
    unittest.main()
