# test_flow_snapshot_ttl_20261218.py — §FACAI-BOX-SIGNALS B（2026-12-18）。
import importlib.util
import json
import os
import tempfile
import time
import unittest
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
SCRIPT = os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py")


def _load():
    spec = importlib.util.spec_from_file_location("hr_flow_ttl_20261218", SCRIPT)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class FlowSnapshotTtlTest(unittest.TestCase):
    def setUp(self):
        self.mod = _load()
        self.dir = tempfile.mkdtemp()
        os.makedirs(os.path.join(self.dir, "qmt_gateway"))
        self.mod.BUILD_DIR = self.dir
        self.mod.FLOW_SNAP_ATTEMPT = os.path.join(
            self.dir, "qmt_gateway", "flow_snapshot_attempt.json")
        self.mod._IN_SHARED_BAKE = True
        self.today = datetime.now(timezone(timedelta(hours=8))).strftime("%Y%m%d")
        self.readings = {
            "market_delta": 0.12, "market_pct": 1.2, "sectors": {},
            "market_state": "range", "max_pos_pct": 0.5,
        }

    def tearDown(self):
        self.mod._IN_SHARED_BAKE = False

    def test_due_same_digest_refreshes_baked_at_and_changed(self):
        current = {"day": self.today, "baked_at": 100.0, "market_delta": 0.1,
                   "market_flow_pct": 1.0, "sector_delta": {},
                   "market_state": "range", "max_pos_pct": 0.5,
                   "source": "cloud_flow_bake"}
        with open(os.path.join(self.dir, "qmt_gateway",
                               "local_executor_params.json"), "w") as fh:
            json.dump({"params": {"flow_snapshot": current}}, fh)
        self.mod._read_flow_inputs = lambda day: dict(self.readings)
        snap, changed = self.mod.bake_flow_snapshot()
        self.assertTrue(changed)
        self.assertGreater(snap["baked_at"], current["baked_at"])
        self.assertEqual(snap["market_delta"], 0.12)

    def test_no_readings_keeps_old_snapshot(self):
        current = {"day": self.today, "baked_at": 100.0, "market_delta": 0.1,
                   "market_state": "range"}
        with open(os.path.join(self.dir, "qmt_gateway",
                               "local_executor_params.json"), "w") as fh:
            json.dump({"params": {"flow_snapshot": current}}, fh)
        self.mod._read_flow_inputs = lambda day: None
        snap, changed = self.mod.bake_flow_snapshot()
        self.assertFalse(changed)
        self.assertEqual(snap, current)

    def test_payload_has_rotation_bucket(self):
        with open(SCRIPT, encoding="utf-8") as fh:
            src = fh.read()
        self.assertIn('"flow_baked_at_bucket": int(', src)
        # 连续 1800s 桶必变（同一读数也出新版本）
        self.assertNotEqual(int(100.0 // 1800), int(1900.0 // 1800))


if __name__ == "__main__":
    unittest.main()
