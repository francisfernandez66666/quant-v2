# test_exec_window_unknown_20270102.py -- §504 §ORDER-EXEC-WINDOW + §505 §INFLIGHT-UNKNOWN-STATE.
# Pure ASCII.
import os
import sys
import tempfile
import unittest

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, GW_DIR)

import gateway as gw_mod  # noqa: E402
import qmt_bridge_strategy as bs  # noqa: E402
import store as store_mod  # noqa: E402


def _new_db_path():
    fd, path = tempfile.mkstemp(suffix=".db")
    os.close(fd)
    os.unlink(path)
    return path


class _BridgeCase(unittest.TestCase):
    def setUp(self):
        self.old = (bs._trace, bs._report, bs._record_seen, bs._xt,
                    bs._no_new_order_window, dict(bs._TICK))
        self.reports = []
        self.placed = []
        self.window_calls = []
        placed = self.placed

        class _Stub(object):
            last_resolve_confirmed = True

            def place(self, req):
                placed.append(req)
                return True, "seq:1", ""

            def resolve_order_id(self, signal_id, ref, req=None):
                return ref

        bs._trace = lambda m: None
        bs._report = lambda payload: self.reports.append(payload)
        bs._record_seen = lambda seq: True
        bs._xt = lambda: _Stub()
        bs._no_new_order_window = lambda *a, **kw: (self.window_calls.append(1) or False, "")
        bs._TICK["cfg"] = {"exec_window_guard_enabled": True}

    def tearDown(self):
        (bs._trace, bs._report, bs._record_seen, bs._xt,
         bs._no_new_order_window, old_tick) = self.old
        bs._TICK.clear()
        bs._TICK.update(old_tick)

    def _cmd(self, **kw):
        cmd = {"kind": "order", "seq": "SEQ-EW1", "code": "600000.SH", "side": "\u4e70\u5165",
               "price": 10.0, "qty": 100, "signal_id": "buy:600000:dragon:20270102",
               "valid_until": "2020-01-01T09:14:59+08:00"}
        cmd.update(kw)
        return cmd

    def test_expired_valid_until_refused_no_place(self):
        handled = bs._handle_cmd(self._cmd(), set())
        self.assertTrue(handled)
        self.assertEqual(self.placed, [])
        self.assertEqual(len(self.reports), 1)
        self.assertFalse(self.reports[0]["ok"])
        self.assertTrue(self.reports[0]["err"].startswith("order_window_expired"))

    def test_window_blocked_refused_even_with_future_deadline(self):
        bs._no_new_order_window = lambda *a, **kw: (True, "09:15-09:30")
        handled = bs._handle_cmd(self._cmd(valid_until="2099-01-01T15:00:00+08:00"), set())
        self.assertTrue(handled)
        self.assertEqual(self.placed, [])
        self.assertTrue(self.reports[0]["err"].startswith("order_window_expired"))

    def test_missing_valid_until_fails_closed(self):
        bs._handle_cmd(self._cmd(valid_until=""), set())
        self.assertEqual(self.placed, [])
        self.assertTrue(self.reports[0]["err"].startswith("order_window_expired"))

    def test_guard_off_keeps_legacy_zero_query_path(self):
        bs._TICK["cfg"] = {"exec_window_guard_enabled": False}
        handled = bs._handle_cmd(self._cmd(valid_until=""), set())
        self.assertTrue(handled)
        self.assertEqual(len(self.placed), 1)
        self.assertEqual(self.window_calls, [], "guard off must not query the window")

    def test_window_math_half_open(self):
        blocked, label = bs._no_new_order_window_at(bs.DEFAULT_NO_NEW_ORDER_WINDOWS, 9 * 60 + 15)
        self.assertTrue(blocked)
        self.assertEqual(label, "09:15-09:30")
        self.assertFalse(bs._no_new_order_window_at(bs.DEFAULT_NO_NEW_ORDER_WINDOWS, 9 * 60 + 30)[0])
        self.assertTrue(bs._no_new_order_window_at(bs.DEFAULT_NO_NEW_ORDER_WINDOWS, 14 * 60 + 52)[0])


class _GatewayCase(unittest.TestCase):
    def setUp(self):
        self.cfg = {
            "listen": "127.0.0.1:0", "token": "tk", "broker": "mock", "account": "T0001",
            "db": _new_db_path(), "report_url": "", "report_token": "", "reconcile_sec": 0,
            "failover_enable": False, "user_id": "uA",
        }
        self.gw = gw_mod.Gateway(self.cfg)
        self.store = self.gw.store

    def tearDown(self):
        try:
            self.gw.stop()
        except Exception:
            pass

    def _order_row(self, **kw):
        row = {"order_id": "O1", "code": "600000.SH", "side": "\u4e70\u5165", "status": "\u5df2\u62a5",
               "qty": 100, "filled_qty": 0, "price": 10.0, "remark": "",
               "side_known": True, "created_at": gw_mod._now_cn()[:10] + " 09:31:00"}
        row.update(kw)
        return row

    def test_dispatch_valid_until_persisted_and_forwarded(self):
        seq = self.store.dispatch_enqueue_order({
            "signal_id": "S-VU", "code": "600000.SH", "side": "\u4e70\u5165",
            "price": 10.0, "qty": 100, "valid_until": "2027-01-02T14:52:00+08:00"})
        rows = self.store.dispatch_pending(limit=5)
        row = [r for r in rows if r["seq"] == seq][0]
        self.assertEqual(row["valid_until"], "2027-01-02T14:52:00+08:00")
        cmd = self.gw._cmd_from_dispatch(row)
        self.assertEqual(cmd["valid_until"], "2027-01-02T14:52:00+08:00")

    def test_reap_writes_unresolved_state_and_late_snapshot_converges(self):
        self.store.claim_order({"signal_id": "S-R1", "code": "600000.SH", "side": "\u4e70\u5165",
                                "price": 10.0, "qty": 100, "user_id": "uA"})
        seq = self.store.dispatch_enqueue_order({
            "signal_id": "S-R1", "code": "600000.SH", "side": "\u4e70\u5165",
            "price": 10.0, "qty": 100, "valid_until": "2027-01-02T14:52:00+08:00"}, user_id="uA")
        self.store.dispatch_mark_inflight([seq])
        with self.store._lock:
            self.store._conn.execute("UPDATE dispatch SET inflight_at='2020-01-01 09:00:00' WHERE seq=?", (seq,))
            self.store._conn.commit()
        reaped = self.gw._reap_dispatch_inflight("test")
        self.assertEqual(reaped, 1)
        row = self.store.order_by_signal("S-R1")
        self.assertEqual(row["status"], store_mod.UNRESOLVED_STATUS)
        # 待核对 participates in in-flight budget (pending buys include it)
        pb = self.store.pending_buys("uA", gw_mod._now_cn()[:10]) if hasattr(self.store, "pending_buys") else None
        self.assertIsNone(pb)  # Go-side ledger owns budget; gateway only exposes the status
        # Late trusted ORDER snapshot converges 待核对 -> 已报, then normal advancement.
        self.gw._apply_orders_snapshot({"type": "orders_snapshot", "synced": True,
                                        "data_ts": "2027-01-02#000001",
                                        "orders": [self._order_row(order_id=seq, remark="S-R1", status="\u5df2\u62a5")]})
        self.assertEqual(self.store.order_by_signal("S-R1")["status"], "\u5df2\u62a5")
        self.gw._apply_orders_snapshot({"type": "orders_snapshot", "synced": True,
                                        "data_ts": "2027-01-02#000002",
                                        "orders": [self._order_row(order_id=seq, remark="S-R1", status="\u5df2\u6210",
                                                                   filled_qty=100)]})
        self.assertEqual(self.store.order_by_signal("S-R1")["status"], "\u5df2\u6210")

    def test_window_expired_result_is_retryable_send_failed(self):
        self.store.claim_order({"signal_id": "S-W1", "code": "600000.SH", "side": "\u4e70\u5165",
                                "price": 10.0, "qty": 100, "user_id": "uA"})
        seq = self.store.dispatch_enqueue_order({
            "signal_id": "S-W1", "code": "600000.SH", "side": "\u4e70\u5165",
            "price": 10.0, "qty": 100}, user_id="uA")
        self.store.dispatch_mark_inflight([seq])
        self.gw._apply_order_result({"seq": seq, "ok": False, "order_id": "",
                                     "err": "order_window_expired: valid_until=2020-01-01T09:14:59+08:00"})
        row = self.store.order_by_signal("S-W1")
        self.assertEqual(row["status"], "\u53d1\u9001\u5931\u8d25")
        self.assertEqual(self.store.dispatch_get(seq)["status"], "done")


class _StatusAdvance(unittest.TestCase):
    def test_unresolved_transitions(self):
        # A23
        self.assertFalse(store_mod.order_status_advance("\u5df2\u5e9f", "\u5df2\u62a5"))
        self.assertTrue(store_mod.order_status_advance(store_mod.UNRESOLVED_STATUS, "\u5df2\u62a5"))
        self.assertFalse(store_mod.order_status_advance(store_mod.UNRESOLVED_STATUS, "\u53d1\u9001\u5931\u8d25"))
        self.assertTrue(store_mod.order_status_advance(store_mod.UNRESOLVED_STATUS, "\u5df2\u6210"))


if __name__ == "__main__":
    unittest.main()
