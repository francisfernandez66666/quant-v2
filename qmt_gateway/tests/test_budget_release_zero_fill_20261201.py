# -*- coding: utf-8 -*-
"""Zero-fill terminal (cancelled / rejected) must release today's buy budget.

Owner 2026-12-01: a manual cancel on the client releases the journal at once,
and a rejected order (live 002771 below limit-down) frees its money the same
round instead of waiting for the next bake. Also covers the board-price clamp
on the pullback limit price.
"""

import importlib.util
import os
import sys
import types
import unittest

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, GW_DIR)

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_budget_release_20261201", os.path.join(GW_DIR, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)

# The repo template carries only the strategy body; shared helpers live in the
# built artifact. Inject minimal stand-ins so the tested paths stay pure.
import datetime as _dt

mod.now_cn = lambda: _dt.datetime.now()
mod.day_key = lambda moment: moment.strftime("%Y%m%d")


def _order(oid, sym="600000", terminal=True, cancel=True, traded=0.0, qty=1000, price=10.0):
    return {"order_id": oid, "symbol": sym, "status": "已撤" if cancel else "已报",
            "terminal": terminal, "cancel_like": bool(terminal and traded <= 0.0),
            "qty": qty, "traded": traded, "price": price,
            "side": "buy", "short_code": "FC" + sym}


class TestZeroFillTerminalRelease(unittest.TestCase):
    def setUp(self):
        mod.PARAMS = {"signal_codes": {"FC000001": "600000"},
                      "order_amount_cap": 20000, "min_order_amount": 10000}
        mod._STATE["open_buys"] = {}
        mod._STATE["sent"] = set()
        mod._STATE["buy_intents"] = set()
        mod._STATE["buy_amounts"] = {}
        mod._STATE["released_orders"] = set()
        mod._STATE["released_day"] = "20261201"

    def test_cancelled_row_reserves_nothing(self):
        rows = mod._pending_buy_rows([_order("C1")])
        self.assertEqual(rows, [])

    def test_working_row_still_reserves(self):
        rows = mod._pending_buy_rows([_order("W1", terminal=False, cancel=False)])
        self.assertEqual(len(rows), 1)
        self.assertEqual(float(rows[0]["remain"]) * float(rows[0]["price"]), 10000.0)

    def test_cancelled_intent_releases_journal_once(self):
        day = "20261201"
        mod._STATE["sent"].add((day, "600000", "FC000001"))
        mod._STATE["buy_intents"].add((day, "600000"))
        mod._STATE["buy_amounts"][(day, "600000")] = 10000.0
        released = mod._reconcile_session_intents([_order("C2")], day)
        self.assertEqual(released, ["FC000001"])
        self.assertNotIn((day, "600000"), mod._STATE["buy_intents"])
        self.assertNotIn((day, "600000"), mod._STATE["buy_amounts"])
        # idempotent: the same dead order must not release again
        mod._STATE["sent"].add((day, "600000", "FC000001"))
        mod._STATE["buy_intents"].add((day, "600000"))
        self.assertEqual(mod._reconcile_session_intents([_order("C2")], day), [])

    def test_cancelled_plus_working_buy_keeps_journal(self):
        day = "20261201"
        mod._STATE["sent"].add((day, "600000", "FC000001"))
        mod._STATE["buy_intents"].add((day, "600000"))
        rows = [_order("C3"), _order("W2", terminal=False, cancel=False)]
        self.assertEqual(mod._reconcile_session_intents(rows, day), [])
        self.assertIn((day, "600000"), mod._STATE["buy_intents"])


class _FakeContextInfo(object):
    """Only get_instrument_detail is reachable; everything else stays absent."""

    def __init__(self, detail):
        self._detail = detail

    def get_instrument_detail(self, code):
        return self._detail


class TestLimitPriceClamp(unittest.TestCase):
    def setUp(self):
        mod.PARAMS = {"vwap_pullback_pct": 0.7}

    def test_pullback_below_limit_down_is_clamped(self):
        ctx = _FakeContextInfo({"UpStopPrice": 21.84, "DownStopPrice": 19.66})
        self.assertEqual(mod._instrument_limit_prices(ctx, "002771.SZ"), (21.84, 19.66))
        price = mod._pullback_limit_price(19.66, 19.66, 21.84, 19.66)
        self.assertEqual(price, 19.66)

    def test_missing_board_price_stays_fail_closed(self):
        ctx = _FakeContextInfo({"UpStopPrice": 21.84})
        self.assertIsNone(mod._instrument_limit_prices(ctx, "002771.SZ"))
        self.assertIsNone(mod._pullback_limit_price(19.66, 19.66, None, None))

    def test_pullback_above_limit_up_is_clamped(self):
        price = mod._pullback_limit_price(22.0, 21.0, 20.5, 18.0)
        self.assertEqual(price, 20.5)


if __name__ == "__main__":
    unittest.main()
