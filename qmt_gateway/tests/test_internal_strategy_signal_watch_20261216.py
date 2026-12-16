# test_internal_strategy_signal_watch_20261216.py -- SIGNAL-WATCH 2026-12-16
#
# Behavioural locks for the built-in strategy's signal-watch cancel leg:
#   * absent heartbeat = idle (never cancel on an empty round snapshot)
#   * a buy whose signal key went stale past its grace cancels (signal_gone)
#   * a live opposing sell reading on the same name cancels (signal_reversed)
#   * sell orders use their own knob, and stay untouched when it is off
#   * T legs are never signal-watched
#   * cancel_leg has exactly one _cancel( call point
#
# English: locks for the box built-in strategy signal-watch cancel leg.
import importlib.util
import os
import re
import sys
import unittest
from datetime import datetime

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, GW_DIR)

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_signal_watch_20261216", os.path.join(GW_DIR, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)

import local_executor as lex  # noqa: E402

# The template file keeps SHARED CODE empty until the carrier build injects it;
# direct-load tests supply the shared helpers cancel_leg reads from its module.
for _name in ("hhmm_now", "day_key", "rule_is_trading_day", "rule_no_cancel_window"):
    if not hasattr(mod, _name):
        setattr(mod, _name, getattr(lex, _name))

_DAY = "20261216"
_MOMENT = datetime(2026, 12, 16, 10, 30)


# _Base 装载内置策略模块并补齐沙箱注入的共享函数（测试里直接 import 文件时不带共享段）。
class _Base(unittest.TestCase):
    def setUp(self):
        self.now = 1797300000.0
        self.calls = []
        self._orig = {
            "PARAMS": mod.PARAMS,
            "_STATE": mod._STATE,
            "_trade_session_ok": mod._trade_session_ok,
            "_ops_budget_used": mod._ops_budget_used,
            "_now_ts": mod._now_ts,
            "_cancel": mod._cancel,
        }
        mod.PARAMS = {
            "stale_order_sec": 600,
            "close_sweep_from": "14:50",
            "max_ops_per_min": 30,
            "no_cancel_windows": [],
            "non_trading_weekdays": [5, 6],
            "signal_gone_cancel_sec": 0,
            "sell_signal_gone_cancel_sec": 0,
            "t_signal_codes": {
                "t_buy_first": "TB", "t_buy_first_pair": "TS", "t_close_out": "TC",
                "t_sell_first": "XB", "t_sell_pair": "XS",
            },
        }
        mod._STATE = {
            "ops": [], "cancel_tried": [], "sent": set(), "warned": {},
            "cancel_watch_key": None, "cancel_whys": {},
            "live": {"day": struct_day(), "at": 0.0, "shorts": set(), "sides": {},
                     "sell_syms": set(), "priced": 0},
            "sig_last": {}, "short_side": {},
        }
        mod._trade_session_ok = lambda moment=None: (True, "ok")
        mod._ops_budget_used = lambda: 0
        mod._now_ts = lambda: self.now

        def fake_cancel(ctx, oid):
            self.calls.append(oid)
            return True, "ok"

        mod._cancel = fake_cancel

    def tearDown(self):
        mod.PARAMS = self._orig["PARAMS"]
        mod._STATE = self._orig["_STATE"]
        mod._trade_session_ok = self._orig["_trade_session_ok"]
        mod._ops_budget_used = self._orig["_ops_budget_used"]
        mod._now_ts = self._orig["_now_ts"]
        mod._cancel = self._orig["_cancel"]

    def seed_live(self, at=None, shorts=(), sell_syms=()):
        mod._STATE["live"] = {
            "day": _DAY, "at": self.now if at is None else at,
            "shorts": set(shorts), "sides": {}, "sell_syms": set(sell_syms),
            "priced": 1,
        }

    def row(self, short="PB600000", symbol="600000.SH", oid="OID-1"):
        return {"order_id": oid, "short_code": short, "symbol": symbol,
                "side": "buy", "price": 10.0, "qty": 1000, "traded": 0.0,
                "terminal": False, "order_time": self.now - 5.0}

    def run_leg(self, rows):
        return mod.cancel_leg(None, rows, _MOMENT)


def struct_day():
    return _DAY


class TestSignalWatchCancelsGoneBuy(_Base):
    def test_heartbeat_absent_is_idle(self):
        mod.PARAMS["signal_gone_cancel_sec"] = 30
        mod.PARAMS["sell_signal_gone_cancel_sec"] = 60
        mod._STATE["live"] = {}
        mod._STATE["short_side"] = {(_DAY, "PB600000"): "buy"}
        mod._STATE["sig_last"] = {(_DAY, "PB600000"): self.now - 200.0}
        done = self.run_leg([self.row()])
        self.assertEqual(done, [])
        self.assertEqual(self.calls, [])

    def test_buy_gone_cancels(self):
        mod.PARAMS["signal_gone_cancel_sec"] = 30
        self.seed_live(shorts=())
        mod._STATE["short_side"] = {(_DAY, "PB600000"): "buy"}
        mod._STATE["sig_last"] = {(_DAY, "PB600000"): self.now - 200.0}
        done = self.run_leg([self.row()])
        self.assertEqual(done, ["OID-1"])
        self.assertEqual(self.calls, ["OID-1"])
        self.assertEqual(mod._STATE["cancel_whys"]["OID-1"], "signal_gone")


class TestSignalWatchCancelsReversedBuy(_Base):
    def test_buy_reversed_cancels(self):
        mod.PARAMS["signal_gone_cancel_sec"] = 30
        self.seed_live(shorts=("PB600000",), sell_syms=("600000",))
        mod._STATE["short_side"] = {(_DAY, "PB600000"): "buy"}
        mod._STATE["sig_last"] = {(_DAY, "PB600000"): self.now - 5.0}
        done = self.run_leg([self.row()])
        self.assertEqual(done, ["OID-1"])
        self.assertEqual(self.calls, ["OID-1"])
        self.assertEqual(mod._STATE["cancel_whys"]["OID-1"], "signal_reversed")


class TestSignalWatchSellScope(_Base):
    def test_sell_gone_cancels(self):
        mod.PARAMS["sell_signal_gone_cancel_sec"] = 60
        self.seed_live(shorts=())
        mod._STATE["short_side"] = {(_DAY, "SL600000"): "sell"}
        mod._STATE["sig_last"] = {(_DAY, "SL600000"): self.now - 200.0}
        done = self.run_leg([self.row("SL600000")])
        self.assertEqual(done, ["OID-1"])
        self.assertEqual(self.calls, ["OID-1"])
        self.assertEqual(mod._STATE["cancel_whys"]["OID-1"], "signal_gone")

    def test_sell_knob_off_leaves_sell_orders(self):
        mod.PARAMS["signal_gone_cancel_sec"] = 300
        mod.PARAMS["sell_signal_gone_cancel_sec"] = 0
        self.seed_live(shorts=())
        mod._STATE["short_side"] = {(_DAY, "SL600000"): "sell"}
        mod._STATE["sig_last"] = {(_DAY, "SL600000"): self.now - 999.0}
        done = self.run_leg([self.row("SL600000")])
        self.assertEqual(done, [])
        self.assertEqual(self.calls, [])


class TestSignalWatchTAndManualUntouched(_Base):
    def test_t_short_never_touched(self):
        mod.PARAMS["signal_gone_cancel_sec"] = 30
        mod.PARAMS["sell_signal_gone_cancel_sec"] = 30
        self.seed_live(shorts=(), sell_syms=("600000",))
        mod._STATE["short_side"] = {(_DAY, "TB600000"): "buy"}
        mod._STATE["sig_last"] = {(_DAY, "TB600000"): self.now - 900.0}
        done = self.run_leg([self.row("TB600000")])
        self.assertEqual(done, [])
        self.assertEqual(self.calls, [])


class TestSignalWatchSingleCancelExit(unittest.TestCase):
    def test_single_cancel_exit(self):
        path = os.path.join(GW_DIR, "qmt_internal_strategy.py")
        src = open(path, encoding="utf-8").read()
        m = re.search(r"^def cancel_leg\(.*?(?=^def )", src, re.S | re.M)
        self.assertTrue(m, "cancel_leg not found")
        self.assertEqual(m.group(0).count("_cancel("), 1,
                         "cancel_leg must have exactly one _cancel( call point")


if __name__ == "__main__":
    unittest.main()
