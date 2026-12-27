#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Trade-row stock name passthrough (display-only for the trade ledger).

Both carrier paths (embed DEAL rows and legacy query_stock_trades) must carry
the counter's instrument name so Go can write trade_results.name. Name is
display-only: it never enters any idempotency key.
"""
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import qmt_bridge_strategy as bs  # noqa: E402

NAME = "\u8d35\u5dde\u8305\u53f0"


def _obj(**kw):
    attrs = {
        "m_dPrice": 10.05, "m_nVolume": 100, "m_dTradeAmount": 1005.0,
        "m_strRemark": "", "m_strTradeID": "T1", "m_strOrderSysID": "S1",
        "m_nOrderType": 23, "m_strTradeDate": "20261113",
        "m_strTradeTime": "093105",
    }
    attrs.update(kw)
    return type("Row", (), attrs)()


class TestEmbedTradesName(unittest.TestCase):
    def _ops_with(self, rows):
        ops = bs._XtOps(account="ACC", dry_run=True, xt_path="", session_id=2)
        ops._gtdd = lambda table: rows
        ops._obj_code = lambda o: "600519.SH"
        return ops

    def test_instrument_name_field(self):
        row = self._ops_with([_obj(m_strInstrumentName=NAME)]).embed_trades_rows()[0]
        self.assertEqual(row["name"], NAME)

    def test_stock_name_fallback(self):
        row = self._ops_with([_obj(stock_name=NAME)]).embed_trades_rows()[0]
        self.assertEqual(row["name"], NAME)

    def test_missing_name_emits_empty_string(self):
        row = self._ops_with([_obj()]).embed_trades_rows()[0]
        self.assertEqual(row["name"], "")


class _Trader:
    def __init__(self, rows):
        self.rows = rows

    def query_stock_trades(self, acc):
        return self.rows


class TestQueryTradesName(unittest.TestCase):
    def test_legacy_query_carries_name(self):
        ops = bs._XtOps(account="ACC", dry_run=False, xt_path="", session_id=2)
        ops.embed_usable = lambda: False
        ops.ensure = lambda: None
        ops._acc = "ACC"
        ops._trader = _Trader([_obj(
            stock_code="600519.SH", order_remark="", executed_price=10.05,
            executed_volume=100, executed_amount=1005.0, executed_id="T1",
            trd_time="20261113093105", stock_name=NAME)])
        row = ops.query_trades()[0]
        self.assertEqual(row["name"], NAME)
        self.assertEqual(row["code"], "600519.SH")

    def test_legacy_query_missing_name_is_empty_string(self):
        ops = bs._XtOps(account="ACC", dry_run=False, xt_path="", session_id=2)
        ops.embed_usable = lambda: False
        ops.ensure = lambda: None
        ops._acc = "ACC"
        ops._trader = _Trader([_obj(
            stock_code="600519.SH", order_remark="", executed_price=10.05,
            executed_volume=100, executed_amount=1005.0, executed_id="T1",
            trd_time="20261113093105")])
        self.assertEqual(ops.query_trades()[0]["name"], "")


if __name__ == "__main__":
    unittest.main()
