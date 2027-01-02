# test_day_loss_unproven_20270102.py -- §507 §DAY-LOSS-UNPROVEN.
# Pure ASCII. Unknown-side DEAL rows or non-finite sell inputs must make the
# day-loss reading unprovable (fail closed) and refuse new buys this round.
import copy
import datetime
import json
import math
import os
import sys
import tempfile
import unittest

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
PARAMS_JSON = os.path.join(GW_DIR, "local_executor_params.json")
sys.path.insert(0, os.path.join(GW_DIR, "tests"))
sys.path.insert(0, GW_DIR)

from test_internal_strategy_sandbox import build_sandbox, load_module  # noqa: E402

_TMP = tempfile.mkdtemp(prefix="qmt-day-loss-")
_RC, _OUT, _ART = build_sandbox(_TMP)
if _RC != 0:
    raise RuntimeError("sandbox build failed: " + _OUT[-800:])


def _load():
    return load_module(_ART, "qmt_day_loss_artifact")


class _Deal(object):
    def __init__(self, **kw):
        defaults = {"m_strInstrumentID": "600000.SH", "m_dPrice": 10.0,
                    "m_nVolume": 100, "m_dTradeAmount": 1000.0, "m_nOrderType": 23}
        defaults.update(kw)
        for k, v in defaults.items():
            setattr(self, k, v)


class DayLossUnprovenTest(unittest.TestCase):
    def setUp(self):
        self.m = _load()
        self.m.PARAMS = copy.deepcopy(json.load(open(PARAMS_JSON, encoding="utf-8"))["params"])
        self.m._STATE["acct"] = "8001"
        self.m._warned = set()

    def _deals(self, rows):
        self.m._counter_rows = lambda table: rows if table == "DEAL" else []
        return self.m._deals()

    def test_unknown_side_makes_reading_unprovable(self):
        deals = self._deals([_Deal(m_nOrderType=99)])
        self.assertEqual(deals[0]["side_known"], False)
        pnl, ok = self.m._day_loss_pct(deals, {}, "20270102")
        self.assertIsNone(pnl)
        self.assertFalse(ok)

    def test_risk_prepare_marks_reason_and_buy_gate_refuses(self):
        self.m._counter_rows = lambda table: [_Deal(m_nOrderType=99)] if table == "DEAL" else []
        summary = self.m._new_round_summary()
        moment = datetime.datetime(2027, 1, 2, 10, 0, 0)
        out = self.m._run_round_risk_prepare({}, 100000.0, 50000.0, moment, summary)
        self.assertFalse(out[4])  # loss_ok
        self.assertIn("day_loss_unproven", [r.get("reason") for r in summary["skipped"]])
        placed = []
        self.m._place = lambda ci, sig: (placed.append(sig), (True, ""))[1]
        res = self.m._run_round_buy_gates(None, "600000.SH", {}, {"price": 10.0},
                                          "v1-IX100000600", "20270102", 0.0, summary,
                                          {}, out[1], out[4], out[3], out[5], out[6],
                                          100000.0, out[0], 0, {}, 1796000000)
        self.assertIsNone(res)
        self.assertEqual(placed, [])
        self.assertIn("day_loss_unprovable", [r.get("reason") for r in summary["skipped"]])

    def test_nan_sell_price_makes_reading_unprovable(self):
        deals = self._deals([_Deal(m_nOrderType=24, m_dPrice=float("nan"))])
        self.assertFalse(deals[0]["side_known"])
        pnl, ok = self.m._day_loss_pct(deals, {}, "20270102")
        self.assertIsNone(pnl)
        self.assertFalse(ok)

    def test_finite_buy_sell_rows_keep_today_values(self):
        rows = [
            _Deal(m_strInstrumentID="600000.SH", m_nOrderType=23, m_dPrice=10.0, m_nVolume=100),
            _Deal(m_strInstrumentID="600000.SH", m_nOrderType=24, m_dPrice=11.0, m_nVolume=100),
        ]
        deals = self._deals(rows)
        self.assertTrue(all(r["side_known"] for r in deals))
        self.m._basis_of = lambda sym, day, cost, qty: 10.0
        pnl, ok = self.m._day_loss_pct(deals, {"600000.SH": {"cost": 10.0, "qty": 100}}, "20270102")
        self.assertTrue(ok)
        self.assertAlmostEqual(pnl, 100.0, places=6)


if __name__ == "__main__":
    unittest.main()
