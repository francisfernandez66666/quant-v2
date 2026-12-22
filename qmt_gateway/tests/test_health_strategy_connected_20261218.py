# test_health_strategy_connected_20261218.py — §FACAI-BOX-SIGNALS 健康探测（2026-12-18）。
import importlib.util
import os
import sys
import tempfile
import time
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
sys.path.insert(0, GATEWAY)

spec = importlib.util.spec_from_file_location(
    "gateway_health_20261218", os.path.join(GATEWAY, "gateway.py"))
gw = importlib.util.module_from_spec(spec)
spec.loader.exec_module(gw)


class StrategyConnectedHealthTest(unittest.TestCase):
    def _gw(self, cfg=None):
        c = {"listen": "127.0.0.1:0", "token": "tk-health", "broker": "mock",
             "db": os.path.join(tempfile.mkdtemp(), "t.db")}
        c.update(cfg or {})
        return gw.Gateway(c)

    def _touch_log(self, root, age_sec=0):
        log_dir = os.path.join(root, "userdata", "log")
        os.makedirs(log_dir, exist_ok=True)
        path = os.path.join(log_dir, "XtClient_FormulaOutput_20261218.log")
        with open(path, "w") as fh:
            fh.write("x\n")
        if age_sec:
            t = time.time() - age_sec
            os.utime(path, (t, t))
        return path

    def test_running_and_fresh_log_marks_connected_and_ready(self):
        root = tempfile.mkdtemp()
        strat = os.path.join(root, "python", "FACAI_CARRIER.py")
        os.makedirs(os.path.dirname(strat), exist_ok=True)
        self._touch_log(root, age_sec=5)
        g = self._gw({"carrier_strategy_file": strat})
        with mock.patch.object(gw.box_liveness, "client_process_state",
                               return_value="running"):
            h = g._health_payload()
        self.assertTrue(h["strategy_connected"])
        self.assertTrue(h["live_ready"])
        self.assertEqual(h["client_proc"], "running")
        self.assertGreaterEqual(h["strategy_log_age_sec"], 0)

    def test_stopped_unknown_or_stale_marks_disconnected(self):
        root = tempfile.mkdtemp()
        strat = os.path.join(root, "python", "FACAI_CARRIER.py")
        os.makedirs(os.path.dirname(strat), exist_ok=True)
        self._touch_log(root, age_sec=600)
        for proc in ("stopped", "unknown"):
            g = self._gw({"carrier_strategy_file": strat})
            with mock.patch.object(gw.box_liveness, "client_process_state",
                                   return_value=proc):
                h = g._health_payload()
            self.assertFalse(h["strategy_connected"], proc)
            self.assertFalse(h["live_ready"], proc)
        # 日志缺失同样 fail-closed
        g = self._gw({"carrier_strategy_file": os.path.join(root, "none.py")})
        with mock.patch.object(gw.box_liveness, "client_process_state",
                               return_value="running"):
            h = g._health_payload()
        self.assertFalse(h["strategy_connected"])
        self.assertEqual(h["strategy_log_age_sec"], -1)

    def test_health_passes_configured_client_exe_to_probe(self):
        root = tempfile.mkdtemp()
        strat = os.path.join(root, "python", "FACAI_CARRIER.py")
        os.makedirs(os.path.dirname(strat), exist_ok=True)
        self._touch_log(root, age_sec=5)
        exe = r"C:\QMT_FACAI\bin.x64\XtItClient.exe"
        g = self._gw({"carrier_strategy_file": strat, "carrier_client_exe": exe})
        with mock.patch.object(gw.box_liveness, "client_process_state_by_path",
                               return_value="running") as probe:
            g._health_payload()
        probe.assert_called_once_with(exe)

    def test_default_alive_max_age_is_180(self):
        self.assertEqual(gw.DEFAULT_CONFIG.get("strategy_alive_max_age_sec"), 180)
        root = tempfile.mkdtemp()
        strat = os.path.join(root, "python", "FACAI_CARRIER.py")
        os.makedirs(os.path.dirname(strat), exist_ok=True)
        self._touch_log(root, age_sec=170)
        g = self._gw({"carrier_strategy_file": strat})
        with mock.patch.object(gw.box_liveness, "client_process_state",
                               return_value="running"):
            self.assertTrue(g._health_payload()["strategy_connected"])
        self._touch_log(root, age_sec=200)
        with mock.patch.object(gw.box_liveness, "client_process_state",
                               return_value="running"):
            self.assertFalse(g._health_payload()["strategy_connected"])


if __name__ == "__main__":
    unittest.main()
