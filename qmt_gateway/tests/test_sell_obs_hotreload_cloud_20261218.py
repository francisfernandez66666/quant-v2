# test_sell_obs_hotreload_cloud_20261218.py — §SELL-OBS-HOTRELOAD 云端注入与盒端上行腿。
#
# 只验证热更 loader 的 fail-closed 与上行事件/cursor 契约；不连生产、不写密钥。
import importlib.util
import json
import os
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
sys.path.insert(0, GW_DIR)

import report_uplink as up

_SPEC = importlib.util.spec_from_file_location(
    "carrier_hot_reload_sell_obs", os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py"))
hot = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(hot)

BJ = timezone(timedelta(hours=8))
FIXED = datetime(2026, 12, 18, 10, 0, tzinfo=BJ).timestamp()
DAY = "20261218"
SNAP = "SELL_OBS_SNAP v=1 day=%s at=%d n=0" % (DAY, int(FIXED))


class SellObsHotReloadCloudTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.path = os.path.join(self.tmp.name, "sell_obs_snapshot.json")
        self.now = datetime.fromtimestamp(FIXED, tz=timezone.utc)
        self.params = {"sell_obs_restore_max_age_sec": 600}

    def _write(self, day=DAY, received=None, snapshot=SNAP):
        doc = {"day": day, "at": datetime.fromtimestamp(FIXED, BJ).isoformat(),
               "received_at": (received or self.now).isoformat(),
               "strategy_version": "vtest", "snapshot": snapshot}
        with open(self.path, "w", encoding="utf-8") as fh:
            json.dump(doc, fh)

    def test_runtime_key_and_static_negative(self):
        self.assertIn("sell_obs_snapshot", hot.RUNTIME_PARAM_KEYS)
        self.assertNotIn("sell_obs_snapshot", hot.RETIRED_PARAM_KEYS)
        src = open(os.path.join(REPO, "qmt_gateway", "local_executor_params.json"),
                   encoding="utf-8").read()
        self.assertNotIn('"sell_obs_snapshot"', src)
        self.assertIn('"sell_obs_restore_max_age_sec": 600', src)

    def test_loader_fresh_and_fail_closed(self):
        # 中文：热更 loader 与盒端上行事件/游标行为断言。
        self._write()
        text, reason, meta = hot.load_sell_obs_snapshot(self.params, now=self.now, path=self.path)
        self.assertEqual(reason, "ok")
        self.assertEqual(text, SNAP)
        self.assertEqual(meta["day"], DAY)
        for mutate in [
            lambda: self._write(day="20261219"),
            lambda: self._write(received=self.now - timedelta(seconds=601)),
            lambda: self._write(snapshot=SNAP.replace("n=0", "ok=0 reason=overflow")),
        ]:
            mutate()
            text, reason, _meta = hot.load_sell_obs_snapshot(
                self.params, now=self.now, path=self.path)
            self.assertIsNone(text)
            self.assertNotEqual(reason, "ok")
        self._write()
        self.params["sell_obs_restore_max_age_sec"] = 0
        text, reason, _meta = hot.load_sell_obs_snapshot(
            self.params, now=self.now, path=self.path)
        self.assertIsNone(text)
        self.assertEqual(reason, "knob")

    def test_uplink_advances_cursor_without_marker(self):
        root = self.tmp.name
        qmt = os.path.join(root, "QMT")
        log_dir = os.path.join(qmt, "userdata", "log")
        os.makedirs(log_dir)
        strategy = os.path.join(qmt, "python", "installed.py")
        os.makedirs(os.path.dirname(strategy))
        with open(strategy, "w", encoding="utf-8") as fh:
            fh.write('STRATEGY_VERSION = "vtest"\n')
        log = os.path.join(log_dir, "XtClient_FormulaOutput_20261218.log")
        with open(log, "w", encoding="utf-8") as fh:
            fh.write("garbage\n[local_strategy] no snapshot here\nnext line\n")
        cfg = os.path.join(root, "config.xt.json")
        with open(cfg, "w", encoding="utf-8") as fh:
            json.dump({"token": "fake", "user_id": "u_leg01",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_strategy_file": strategy,
                       "uplink_state_dir": root}, fh)
        client = up.ReportUplink(cfg, now_fn=lambda: FIXED, opener=lambda *a: 200)
        self.assertEqual(client.build_events(types=["sell_obs_snapshot"]), [])
        client.run_once(types=["sell_obs_snapshot"])
        cursor = os.path.join(root, "sell_obs_log_state.json")
        self.assertTrue(os.path.exists(cursor))
        state = json.load(open(cursor, encoding="utf-8"))
        self.assertEqual(state["log_path"], log)
        self.assertGreater(state["offset"], 0)
        self.assertNotIn("token", json.dumps(state))

    def test_uplink_event_shape_and_cursor(self):
        # 中文：热更 loader 与盒端上行事件/游标行为断言。
        root = self.tmp.name
        qmt = os.path.join(root, "QMT")
        log_dir = os.path.join(qmt, "userdata", "log")
        os.makedirs(log_dir)
        strategy = os.path.join(qmt, "python", "installed.py")
        os.makedirs(os.path.dirname(strategy))
        with open(strategy, "w", encoding="utf-8") as fh:
            fh.write('STRATEGY_VERSION = "vtest"\n')
        log = os.path.join(log_dir, "XtClient_FormulaOutput_20261218.log")
        with open(log, "w", encoding="utf-8") as fh:
            # 快照行后必须还有后续日志行：单行截断回归（旧实现会拼入后续文本被云端判 invalid）。
            fh.write("garbage\n[local_strategy] " + SNAP + "\nnext log line\ntrailing\n")
        cfg = os.path.join(root, "config.xt.json")
        with open(cfg, "w", encoding="utf-8") as fh:
            json.dump({"token": "fake", "user_id": "u_leg01",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_strategy_file": strategy,
                       "uplink_state_dir": root}, fh)
        client = up.ReportUplink(cfg, now_fn=lambda: FIXED, opener=lambda *a: 200)
        events = client.build_events(types=["sell_obs_snapshot"])
        self.assertEqual(len(events), 1)
        event = events[0]
        self.assertEqual(set(event.keys()),
                         {"type", "user_id", "day", "at", "strategy_version", "snapshot"})
        self.assertEqual(event["day"], DAY)
        self.assertEqual(event["snapshot"], SNAP)
        self.assertEqual(event["strategy_version"], "vtest")
        cursor = os.path.join(root, "sell_obs_log_state.json")
        self.assertFalse(os.path.exists(cursor))
        client.run_once(types=["sell_obs_snapshot"])
        self.assertTrue(os.path.exists(cursor))
        state = json.load(open(cursor, encoding="utf-8"))
        self.assertEqual(state["log_path"], log)
        self.assertGreater(state["offset"], 0)
        self.assertNotIn("token", json.dumps(state))
        if os.name != "nt":
            self.assertEqual(os.stat(cursor).st_mode & 0o777, 0o600)


if __name__ == "__main__":
    unittest.main()
