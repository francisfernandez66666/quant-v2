# test_entry_controls_and_order_recovery_20270101.py -- WQ1/§490 + WQ2/§491.
# Pure ASCII. Covers real _apply_t_action -> _place admission, exact qty/notional,
# unknown short-code refusal, external pending reserve, and counter-backed order
# read quality / restart inheritance / partial-fill invariants.
import ast
import copy
import importlib.util
import json
import os
import shutil
import sys
import tempfile
import unittest

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
SRC = os.path.join(GW_DIR, "qmt_internal_strategy.py")
PARAMS_JSON = os.path.join(GW_DIR, "local_executor_params.json")
sys.path.insert(0, os.path.join(REPO, "qmt_gateway", "tests"))
from test_internal_strategy_sandbox import build_sandbox, load_module  # noqa: E402

_TMP_DIR = tempfile.mkdtemp(prefix="qmt-entry-controls-")
_RC, _OUT, _ARTIFACT = build_sandbox(_TMP_DIR)
if _RC != 0:
    raise RuntimeError("sandbox build failed: " + _OUT[-800:])


def _load():
    spec = importlib.util.spec_from_file_location("qmt_entry_controls_artifact", _ARTIFACT)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


# 最小 QMT ORDER 柜台行夹具：只带已证实的字段族，便于逐字段注入故障。
class _Row(object):
    """Minimal QMT ORDER row with the proven counter field family."""

    # 用柜台真实字段构造委托行，便于注入部分成交/不可读等故障形态。
    def __init__(self, **kw):
        defaults = {
            "m_strOrderSysID": "S001",
            "m_strInstrumentID": "000513.SZ",
            "m_strRemark": "v1-IX100000513",
            "m_nOrderStatus": 49,
            "m_nOrderVolume": 500,
            "m_nVolumeTraded": 0,
            "m_dOrderPrice": 10.0,
            "m_nDirection": 49,
            "m_nOrderTime": 1796000000,
        }
        defaults.update(kw)
        for k, v in defaults.items():
            setattr(self, k, v)


# 下单事前控制：调用点清单、真实 T 动作放行、未知短码/非法数量金额拒单、外部挂单预留。
class EntryControlsTest(unittest.TestCase):
    def setUp(self):
        self.m = _load()
        self.m.PARAMS = copy.deepcopy(json.load(open(PARAMS_JSON, encoding="utf-8"))["params"])
        self.calls = []
        self.m.PARAMS["builtin_rules"] = ["dragon", "n_shape", "pullback_buy",
                                          "stop_loss", "take_profit", "take_profit_clear",
                                          "reduce_position"]
        self.m.PARAMS["rule_arm"] = dict(self.m.PARAMS.get("rule_arm") or {})
        self.m.PARAMS["rule_arm"]["break_down"] = "live"
        self.m.PARAMS["idle_exit_cfg"] = dict(self.m.PARAMS.get("idle_exit_cfg") or {})
        self.m.PARAMS["idle_exit_cfg"]["enabled"] = True
        self.m.PARAMS["order_amount_cap"] = 0.0
        self.m._STATE["acct"] = "8001"
        self.m._STATE["acct_ok"] = True
        self.m._STATE["ops"] = []
        self.m._STATE["live"] = {"day": "20261231"}
        self.m._STATE["sent"] = set()
        self.m._fn = lambda name: (lambda *a: self.calls.append(a)) if name == "passorder" else None
        self.m._account = lambda: "8001"
        self.m._trade_session_ok = lambda: (True, "")
        self.m._limit_down_guard = lambda ci, s: (True, "")
        self.m.build_remark = lambda *a: "v1-" + a[0]
        self.m._log = lambda *a: None
        self.m._warn_once = lambda *a: None
        self.m.short_code_from_remark = lambda remark: (
            str(remark or "").rsplit("-", 1)[-1] if "-" in str(remark or "") else "")
        self.m._now_ts = lambda: 1796000000.0
        self.m.day_key = lambda dt: "20261231"
        self.m.now_cn = lambda: None

    def _sig(self, **kw):
        sig = {"symbol": "000513.SZ", "side": "buy", "short_code": "D000513",
               "price": 10.0, "qty": 100, "kind": "dragon", "rule_id": "",
               "signal_price": 10.0, "amount": 1000.0}
        if "short" in kw:
            kw["short_code"] = kw.pop("short")
        sig.update(kw)
        return sig

    # 静态 AST 清点：_place/_issue_permit 调用点数与 passorder 唯一出口闭合。
    def test_callsite_inventory_is_closed(self):
        tree = ast.parse(open(SRC, encoding="utf-8").read())
        place = []
        permit = []
        po_direct = []
        for node in ast.walk(tree):
            if isinstance(node, ast.Call) and isinstance(node.func, ast.Name):
                if node.func.id == "_place":
                    place.append(node.lineno)
                elif node.func.id == "_issue_permit":
                    permit.append(node.lineno)
                elif node.func.id == "passorder":
                    po_direct.append(node.lineno)
        self.assertEqual(len(place), 4)
        self.assertEqual(len(permit), 5)
        self.assertEqual(po_direct, [])
        # passorder is reached only via _fn("passorder") inside _place.
        self.assertEqual(open(SRC, encoding="utf-8").read().count('po = _fn("passorder")'), 1)

    # 真实 _apply_t_action 的 open/balance/close 必须签发许可并到达 broker mock。
    def test_apply_t_action_real_path_reaches_permit(self):
        self.m._tick_of = lambda ci, sym: {"last_price": 10.0, "prev_close": 9.9}
        self.m._fresh_tick_of = lambda ci, sym: {"last_price": 10.0}
        self.m._clamp_sell_price = lambda ci, sym, px, ctx: (float(px), "test")
        summary = {"placed": [], "cancelled": []}
        t_actions = {"open": 0, "balance": 0, "close": 0, "hold": 0, "cancel": 0}
        t_skips = {}
        for kind, short, side in (("open_leg", "TB000513", "buy"),
                                  ("balance_leg", "TS000513", "buy"),
                                  ("close_out", "TC000513", "sell")):
            act = {"action": kind, "side": side, "qty": 100,
                   "short_code": short, "detail": {"close_order": True}}
            self.m._apply_t_action(None, act, None, "000513.SZ", "20261231",
                                   summary, t_actions, t_skips, None, None, None)
            self.assertEqual(t_skips.get("pretrade_t_action_unknown", 0), 0, t_skips)
        self.assertEqual(len(self.calls), 3)
        self.assertEqual([t_actions[k] for k in ("open", "balance", "close")], [1, 1, 1])

    def test_unknown_short_code_and_empty_kind_refused(self):
        self.assertEqual(self.m._admit_kind_from_short("ZZ000513"), ("", ""))
        sig = self._sig(short="ZZ000513", kind="")
        self.assertIsNotNone(self.m._issue_permit("builtin", self.m._PERMIT_CALLER["builtin"],
                                                  "20261231", "8001", sig, kind=""))
        ok, why, _ = self.m._verify_permit(sig, "8001", "20261231")
        self.assertFalse(ok)
        self.assertEqual(why, "pretrade_short_unmapped")
        # A known short with a mismatched kind is refused too.
        sig2 = self._sig(short="SL000513", kind="dragon")
        self.m._issue_permit("builtin", self.m._PERMIT_CALLER["builtin"],
                             "20261231", "8001", sig2, kind="dragon")
        ok, why, _ = self.m._verify_permit(sig2, "8001", "20261231")
        self.assertFalse(ok)
        self.assertEqual(why, "pretrade_short_unmapped")
        self.assertEqual(self.calls, [])

    def test_qty_and_notional_fail_closed(self):
        bad = [
            {"qty": True, "amount": 1000.0},
            {"qty": 100.5, "amount": 1005.0},
            {"qty": 100, "price": float("nan"), "amount": 1000.0},
            {"qty": 100, "price": float("inf"), "amount": 1000.0},
            {"qty": 100, "amount": 500.0},   # under-reported notional
            {"qty": 100, "amount": float("nan")},
            {"qty": 100, "amount": float("inf")},
        ]
        for kw in bad:
            sig = self._sig(**kw)
            p = self.m._issue_permit("builtin", self.m._PERMIT_CALLER["builtin"],
                                     "20261231", "8001", sig, kind="dragon")
            self.assertIsNone(p, kw)
            ok, why = self.m._place(None, sig)
            self.assertFalse(ok)
            self.assertEqual(why, "pretrade_missing_admit")
        self.assertEqual(self.calls, [])
        # Cap binds on derived notional even when amount is under-reported.
        self.m.PARAMS["order_amount_cap"] = 900.0
        sig = self._sig(amount=900.0)
        self.assertIsNone(self.m._issue_permit("builtin", self.m._PERMIT_CALLER["builtin"],
                                               "20261231", "8001", sig, kind="dragon"))
        self.assertEqual(self.calls, [])

    def test_external_pending_is_reserved_but_never_cancelled(self):
        rows = [_Row(m_strRemark="MANUAL999", m_nDirection=48,
                     m_nOrderVolume=300, m_nVolumeTraded=100, m_nOrderStatus=49,
                     m_dOrderPrice=10.0, m_strInstrumentID="000513.SZ")]
        self.m._counter_rows = lambda name: rows
        out, ok = self.m._live_orders()
        self.assertTrue(ok)
        self.assertEqual(out, [])
        q = self.m._STATE["order_read_quality"]
        self.assertEqual(q["state"], "nonempty_complete")
        self.assertEqual(q["dropped_foreign"], 1)
        self.assertEqual(len(q["external_reserve"]), 1)
        self.assertEqual(q["external_reserve"][0]["unknown"], False)
        self.assertFalse(q["external_reserve"][0]["cancel_allowed"])
        # WQ1：外部在途买单边 200 股 @10 元 = 2000 元必须进入 pending 预算，绝不撤单。
        pend = self.m._pending_buy_rows([])
        self.assertEqual(round(sum(r["remain"] * r["price"] for r in pend), 2), 2000.0)


# 柜台订单恢复：读错/可证空表/部分行四态、重启继承、部分成交与撤单确认不变量。
class CounterOrderRecoveryTest(unittest.TestCase):
    def setUp(self):
        self.m = _load()
        self.m.PARAMS = copy.deepcopy(json.load(open(PARAMS_JSON, encoding="utf-8"))["params"])
        self.m._STATE["order_raw"] = 0
        self.m._STATE["order_kept"] = 0
        self.m._STATE.pop("order_read_quality", None)
        self.m._log = lambda *a: None
        self.m._warn_once = lambda *a: None
        self.m.short_code_from_remark = lambda remark: (
            str(remark or "").rsplit("-", 1)[-1] if "-" in str(remark or "") else "")
        self.m._order_submit_epoch = lambda item: float(getattr(item, "m_nOrderTime", 0))

    # 读表失败、成功空表与字段漂移部分可读必须严格区分，不把未知读成 0。
    def test_read_error_vs_verified_empty_vs_partial(self):
        self.m._counter_rows = lambda name: None
        rows, ok = self.m._live_orders()
        self.assertEqual((rows, ok), ([], False))
        self.m._counter_rows = lambda name: []
        rows, ok = self.m._live_orders()
        self.assertEqual((rows, ok), ([], True))
        self.assertEqual(self.m._STATE["order_read_quality"]["state"], "verified_empty")
        self.m._counter_rows = lambda name: [_Row(m_nOrderVolume=0, m_dOrderPrice=0.0)]
        rows, ok = self.m._live_orders()
        self.assertTrue(ok)
        self.assertEqual(self.m._STATE["order_read_quality"]["state"], "partial")
        self.assertTrue(rows[0]["size_unknown"])
        self.assertFalse(rows[0]["qty_proven"])
        self.assertIsNone(rows[0]["leaves_qty"])

    def test_restart_inherits_idle_exit_and_partial_fill(self):
        # Partial fill 300 / target 500, leaves derived as 200, order_time kept.
        rows = [_Row(m_strRemark="v1-IX100000513", m_nOrderVolume=500,
                     m_nVolumeTraded=300, m_nOrderStatus=49,
                     m_nOrderTime=1796000000)]
        self.m._counter_rows = lambda name: rows
        out, ok = self.m._live_orders()
        self.assertTrue(ok)
        self.assertEqual(len(out), 1)
        r = out[0]
        self.assertEqual(r["short_code"], "IX100000513")
        self.assertEqual(r["traded"], 300.0)
        self.assertEqual(r["leaves_qty"], 200.0)
        self.assertTrue(r["qty_proven"])
        self.assertFalse(r["cancel_like"])
        self.assertEqual(r["order_time"], 1796000000.0)
        # Replaying the identical snapshot is idempotent.
        out2, ok2 = self.m._live_orders()
        self.assertTrue(ok2)
        self.assertEqual(out2, out)
        self.assertEqual(self.m._STATE["order_read_quality"]["state"], "nonempty_complete")

    def test_terminal_with_traded_and_cancel_confirm_invariants(self):
        filled = _Row(m_strRemark="v1-IX100000513", m_nOrderVolume=500,
                      m_nVolumeTraded=500, m_nOrderStatus=56)
        cancel_pending = _Row(m_strRemark="v1-IX100000513", m_nOrderVolume=500,
                              m_nVolumeTraded=300, m_nOrderStatus=51)
        cancel_confirm = _Row(m_strRemark="v1-IX100000513", m_nOrderVolume=500,
                              m_nVolumeTraded=300, m_nOrderStatus=53)
        self.m._counter_rows = lambda name: [filled, cancel_pending, cancel_confirm]
        out, ok = self.m._live_orders()
        self.assertTrue(ok)
        # Pending cancel keeps active exposure; confirmed cancel leaves zero.
        self.assertEqual([r["leaves_qty"] for r in out], [0.0, 200.0, 0.0])
        self.assertEqual([r["cancel_like"] for r in out], [False, False, False])
        # Traded 300 is preserved on cancel confirmation (never reset to 0).
        self.assertEqual(out[2]["traded"], 300.0)
        self.assertTrue(all(r["qty_proven"] for r in out))

    def test_negative_and_over_total_traded_is_unknown(self):
        bad = _Row(m_nOrderVolume=500, m_nVolumeTraded=600)
        self.m._counter_rows = lambda name: [bad]
        out, ok = self.m._live_orders()
        self.assertTrue(ok)
        self.assertFalse(out[0]["qty_proven"])
        self.assertIsNone(out[0]["leaves_qty"])
        self.assertEqual(self.m._STATE["order_read_quality"]["state"], "partial")
        self.assertEqual(self.m._STATE["order_read_quality"]["invariant_bad"], 1)


def _cleanup():
    shutil.rmtree(_TMP_DIR, ignore_errors=True)


import atexit  # noqa: E402
atexit.register(_cleanup)


if __name__ == "__main__":
    unittest.main()
