# -*- coding: utf-8 -*-
"""§496 / P1-ORDER-UNCONFIRMED-RESTART：未确认委托观察项跨网关重启继承。"""
import json
import os
import sys
import tempfile
import time
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
import gateway as gw_mod  # noqa: E402


class TestUnconfirmedRestart(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.db = os.path.join(self.tmp.name, "gw.db")
        self.cfg = {
            "listen": "127.0.0.1:0", "token": "tk", "broker": "mock", "account": "T0001",
            "db": self.db, "report_url": "", "report_token": "", "reconcile_sec": 0,
            "failover_enable": False, "user_id": "uA",
            "manual_sync_unconfirmed_grace_sec": 60,
        }

    def tearDown(self):
        self.tmp.cleanup()

    def test_survives_restart_and_pop_persists(self):
        gw1 = gw_mod.Gateway(dict(self.cfg))
        try:
            ts = time.time() - 10
            gw1._order_unconfirmed["SIG-RESTART"] = ts
            self.assertTrue(os.path.isfile(self.db + ".unconfirmed.json"))
        finally:
            gw1.stop()
        # 新进程/新 Gateway 实例读回同一个观察项
        gw2 = gw_mod.Gateway(dict(self.cfg))
        try:
            self.assertIn("SIG-RESTART", gw2._order_unconfirmed)
            self.assertAlmostEqual(gw2._order_unconfirmed["SIG-RESTART"], ts, places=3)
            gw2._order_unconfirmed.pop("SIG-RESTART", None)
            self.assertNotIn("SIG-RESTART", gw2._order_unconfirmed)
        finally:
            gw2.stop()
        gw3 = gw_mod.Gateway(dict(self.cfg))
        try:
            self.assertNotIn("SIG-RESTART", gw3._order_unconfirmed)
        finally:
            gw3.stop()

    def test_corrupt_and_stale_sidecar_do_not_block_startup(self):
        # 损坏或过期的伴随文件必须按空启动，仅保留有效期内的正常观察项。
        with open(self.db + ".unconfirmed.json", "w", encoding="utf-8") as fh:
            fh.write("{corrupt")
        gw = gw_mod.Gateway(dict(self.cfg))
        try:
            self.assertEqual(len(gw._order_unconfirmed), 0)
        finally:
            gw.stop()
        with open(self.db + ".unconfirmed.json", "w", encoding="utf-8") as fh:
            json.dump({"OLD": time.time() - 10 * 86400, "BAD": "x", "OK": time.time() - 1}, fh)
        gw2 = gw_mod.Gateway(dict(self.cfg))
        try:
            self.assertEqual(list(gw2._order_unconfirmed.keys()), ["OK"])
        finally:
            gw2.stop()


if __name__ == "__main__":
    unittest.main()
