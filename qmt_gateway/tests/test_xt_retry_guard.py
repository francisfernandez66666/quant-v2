#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§NO-XT-IDLE-RETRY：friend queued+failover=off 禁止空闲重连已退役 xt。"""
import json
import os
import sys
import threading
import unittest
import urllib.error
import urllib.request
from http.server import ThreadingHTTPServer
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from gateway import Gateway, _Handler  # noqa: E402


def new_db_path():
    import tempfile
    fd, path = tempfile.mkstemp(suffix=".db")
    os.close(fd)
    os.unlink(path)
    return path


class TestXtRetryGuard(unittest.TestCase):
    def setUp(self):
        self._servers = []
        self._gws = []

    def tearDown(self):
        for gw in self._gws:
            try:
                gw.stop()
            except Exception:
                pass
        for server in self._servers:
            server.shutdown()
            server.server_close()

    # 构造 friend 档网关最小配置，按 broker/failover_enable 组合验证 xt 空闲重连门控。
    def _make(self, broker="queued", failover=False):
        cfg = {
            "listen": "127.0.0.1:0",
            "token": "tk",
            "broker": broker,
            "account": "T0001",
            "db": new_db_path(),
            "report_url": "",
            "reconcile_sec": 0,
            "failover_enable": failover,
            "failover_sec": 1,
            "bridge_heartbeat_timeout_sec": 15,
            "user_id": "uA",
        }
        gw = Gateway(cfg)
        self._gws.append(gw)
        _Handler.gateway = gw
        server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
        self._servers.append(server)
        port = server.server_address[1]
        threading.Thread(target=server.serve_forever, daemon=True).start()
        return gw, port

    def _req(self, port, method, path, body=None):
        url = "http://127.0.0.1:%d%s" % (port, path)
        data = json.dumps(body).encode("utf-8") if body is not None else None
        req = urllib.request.Request(url, data=data, method=method)
        req.add_header("Content-Type", "application/json")
        req.add_header("Authorization", "Bearer tk")
        try:
            with urllib.request.urlopen(req, timeout=5) as resp:
                return resp.status, json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as e:
            return e.code, json.loads(e.read().decode("utf-8"))

    def _run_loop_once(self, gw, xt_mock, calls_before_stop=1):
        counter = {"n": 0}

        def _wait(_s):
            counter["n"] += 1
            if counter["n"] >= calls_before_stop:
                gw._stop.set()
            return False

        with mock.patch.object(gw._stop, "wait", side_effect=_wait):
            gw._connect_loop()

    def test_T1_friend_bridge_stale_never_calls_xt_connect(self):
        gw, port = self._make(broker="queued", failover=False)
        with mock.patch.object(gw.brokers["xt"], "connect") as xt_connect:
            self._run_loop_once(gw, xt_connect)
            self.assertEqual(xt_connect.call_count, 0)
        status, h = self._req(port, "GET", "/health")
        self.assertEqual(status, 200)
        self.assertEqual(h["broker"], "queued")
        self.assertIs(h["xt_connected"], False)
        self.assertEqual(h["xt_last_fail_at"], "")
        self.assertIs(h["queued_connected"], False)
        self.assertIn("live_ready", h)

    def test_T2_friend_bridge_online_still_no_xt_connect(self):
        gw, port = self._make(broker="queued", failover=False)
        gw.store.bridge_heartbeat()
        with mock.patch.object(gw.brokers["xt"], "connect") as xt_connect:
            self._run_loop_once(gw, xt_connect)
            self.assertEqual(xt_connect.call_count, 0)
        _, h = self._req(port, "GET", "/health")
        self.assertIs(h["queued_connected"], True)

    def test_T3_admin_switch_to_xt_allows_connect(self):
        gw, port = self._make(broker="queued", failover=False)
        status, body = self._req(port, "POST", "/admin/broker", {"broker": "xt"})
        self.assertEqual(status, 200)
        self.assertEqual(body["broker"], "xt")
        self.assertEqual(gw.active_key, "xt")
        with mock.patch.object(gw.brokers["xt"], "connect") as xt_connect:
            self._run_loop_once(gw, xt_connect)
            self.assertGreaterEqual(xt_connect.call_count, 1)

    def test_T4_compat_failover_on_keeps_xt_retry(self):
        gw, _ = self._make(broker="queued", failover=True)
        with mock.patch.object(gw.brokers["xt"], "connect") as xt_connect:
            self._run_loop_once(gw, xt_connect)
            self.assertGreaterEqual(xt_connect.call_count, 1)

    def test_T5_mock_single_channel_unchanged(self):
        gw, _ = self._make(broker="mock", failover=False)
        self.assertNotIn("xt", gw.brokers)
        self.assertEqual(gw.active_key, "mock")
        with mock.patch.object(gw._stop, "wait", side_effect=lambda _s: gw._stop.set()):
            gw._connect_loop()

    def test_T6_guard_body_has_required_predicates(self):
        from pathlib import Path
        src = Path(os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
                   "gateway.py").read_text(encoding="utf-8")
        body = src.split("def _connect_loop(self):", 1)[1].split("\n    def ", 1)[0]
        code_lines = [l for l in body.splitlines() if not l.lstrip().startswith("#")]
        code = "\n".join(code_lines)
        self.assertIn("§NO-XT-IDLE-RETRY", body)
        self.assertIn('key == "xt"', code)
        self.assertIn('self.active_key != "xt"', code)
        self.assertIn('"queued"', code)
        self.assertIn("failover_enable", code)
        lines = body.splitlines()
        guard = next(i for i, l in enumerate(lines) if "§NO-XT-IDLE-RETRY" in l)
        # guard block is 3 lines: comment, if, continue
        block = "\n".join(lines[guard:guard + 3])
        self.assertIn("continue", block)
        connect = next(i for i, l in enumerate(lines) if "b.connect()" in l)
        self.assertLess(guard, connect)


if __name__ == "__main__":
    unittest.main()
