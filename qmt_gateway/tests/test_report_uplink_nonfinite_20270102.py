# -*- coding: utf-8 -*-
# test_report_uplink_nonfinite_20270102.py -- §510 §UPLINK-NONFINITE-QUARANTINE.
# Non-finite fill values (inf/nan) must be quarantined locally (replayable), never
# turned into an illegal JSON event nor dead-lettered; a fixed source row replays.
import json
import os
import sys
import tempfile
import types
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import report_uplink as up  # noqa: E402

FIXED_NOW = 1793772000.0


class _Opener(object):
    def __init__(self, status=200):
        self.status = status
        self.calls = []

    def __call__(self, url, token, body):
        self.calls.append(body.decode("utf-8"))
        return self.status


class NonFiniteQuarantineTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = os.path.join(self.tmp.name, "exports")
        os.makedirs(self.root, exist_ok=True)
        self.config_path = os.path.join(self.tmp.name, "config.xt.json")
        with open(self.config_path, "w", encoding="utf-8") as fh:
            json.dump({"token": "T0KEN", "user_id": "u_nf01",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_export_roots": [self.root],
                       "uplink_state_dir": self.tmp.name}, fh)

    def tearDown(self):
        self.tmp.cleanup()

    def _uplink(self, opener):
        return up.ReportUplink(self.config_path, now_fn=lambda: FIXED_NOW, opener=opener)

    def _row(self, **kw):
        row = {"symbol": "600519", "order_id": "7701", "side": "买入",
               "price": 10.05, "qty": 100, "amount": 1005.0,
               "time": "2026-11-04 09:31:05", "fill_id": "F1", "name": "贵州茅台"}
        row.update(kw)
        return row

    def _build(self, u, rows):
        res = types.SimpleNamespace(asof=FIXED_NOW, file_name="成交-20261104_1.csv")
        u._read_kind = lambda kind: (rows, res)
        return u._build_fill_events()

    def test_infinity_row_quarantined_then_replayed_after_fix(self):
        opener = _Opener()
        u = self._uplink(opener)
        events = self._build(u, [self._row(price="Infinity", amount="Infinity")])
        self.assertEqual(events, [], "non-finite row must not produce a trade event")
        self.assertEqual(len(u.quarantined), 1)
        self.assertEqual(u.quarantined[0]["reason"], "nonfinite_value")
        self.assertEqual(u.dead_hashes, [], "non-finite row must not enter dead_hashes")
        json.dumps(events, allow_nan=False)
        u._save_state()
        with open(u.state_path, encoding="utf-8") as fh:
            state = json.load(fh)
        self.assertEqual(state.get("quarantined_n"), 1)
        self.assertEqual(state.get("dead_hashes"), [])

        # Fixed source row: replays as a normal event and the quarantine clears.
        events2 = self._build(u, [self._row()])
        self.assertEqual(len(events2), 1)
        self.assertEqual(events2[0]["price"], 10.05)
        self.assertEqual(u.quarantined, [])
        u._save_state()
        with open(u.state_path, encoding="utf-8") as fh:
            state2 = json.load(fh)
        self.assertNotIn("quarantined_n", state2)

    def test_nan_row_quarantined(self):
        u = self._uplink(_Opener())
        events = self._build(u, [self._row(price=float("nan"), amount=float("nan"))])
        self.assertEqual(events, [])
        self.assertEqual(len(u.quarantined), 1)
        self.assertEqual(u.dead_hashes, [])
        json.dumps(events, allow_nan=False)

    def test_normal_fill_row_unchanged(self):
        u = self._uplink(_Opener())
        events = self._build(u, [self._row()])
        self.assertEqual(len(events), 1)
        self.assertEqual(events[0]["price"], 10.05)
        self.assertEqual(events[0]["qty"], 100)
        self.assertEqual(u.quarantined, [])


if __name__ == "__main__":
    unittest.main()
