"""§R13 probe 重做的行为锁（2026-12-03）。

必须证明探针回答的是"带价段备注柜台会不会截断"这个真问题，而不是
只在 exact 常开后查有没有成交（旧探针那条假绿路径）。
"""
import os
import sys
import tempfile
import unittest

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
sys.path.insert(0, os.path.join(ROOT, "scripts"))
sys.path.insert(0, os.path.join(ROOT, "qmt_gateway"))

import local_executor  # noqa: E402
import signal_price_probe as probe  # noqa: E402


class TestSignalPriceProbe(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.csv = os.path.join(self.tmp, "Order-20261203.csv")

    def _write(self, remark):
        with open(self.csv, "w", encoding="utf-8") as fh:
            fh.write("券商,资金账号,投资注释\n")
            fh.write("国信,2069008957,%s\n" % remark)

    def test_codec_roundtrip(self):
        ok, why = probe.codec_selfcheck()
        self.assertTrue(ok, why)

    def test_preflight_without_export_is_not_green(self):
        self.assertEqual(probe.preflight()["ok"], 0)
        self.assertEqual(probe.preflight()["reason"], "counter_export_not_supplied")

    def test_preflight_accepts_priced_remark(self):
        remark = local_executor.build_remark("FC300481", "fac_117", 19.62)
        self._write(remark)
        res = probe.preflight(self.csv)
        self.assertEqual(res["ok"], 1, res)
        self.assertGreaterEqual(res["samples"][0]["len"], 26)

    def test_preflight_rejects_truncated_tail(self):
        remark = local_executor.build_remark("FC300481", "fac_117", 19.62)
        self._write(remark[:25])
        res = probe.preflight(self.csv)
        self.assertEqual(res["ok"], 0, res)
        self.assertEqual(res["reason"], "priced_remark_broken")

    def test_preflight_rejects_truncated_price(self):
        self._write("v16-20261111-p19-fac_117-FC300481")
        res = probe.preflight(self.csv)
        self.assertEqual(res["ok"], 0, res)
        self.assertEqual(res["reason"], "priced_remark_broken")

    def test_live_reads_remark_seg(self):
        # 用内存库证明 live 腿会把 remark 的价段反解纳入判据。
        import sqlite3
        from datetime import datetime, timedelta, timezone
        today = datetime.now(timezone(timedelta(hours=8))).strftime("%Y-%m-%d")
        db = os.path.join(self.tmp, "live.db")
        conn = sqlite3.connect(db)
        conn.execute("""CREATE TABLE fills (id INTEGER PRIMARY KEY, order_id TEXT, code TEXT,
                        traded_at TEXT, signal_price REAL, signal_kind TEXT,
                        signal_price_source TEXT, signal_remark TEXT)""")
        conn.execute("""CREATE TABLE orders (order_id TEXT, signal_price REAL)""")
        conn.execute("INSERT INTO orders VALUES ('o1', 19.62)")
        conn.execute("""INSERT INTO fills VALUES (1,'o1','300481.SZ',?,
                        19.62,'fac_117','exact',?)""",
                     (today + " 10:00:00", local_executor.build_remark("FC300481", "fac_117", 19.62)))
        conn.commit(); conn.close()
        res = probe.live(db)
        self.assertEqual(res["ok"], 1, res)
        # 篡改 remark 的价段 -> 当天必须红
        conn = sqlite3.connect(db)
        conn.execute("UPDATE fills SET signal_remark='v16-20261111-FC300481'")
        conn.commit(); conn.close()
        res = probe.live(db)
        self.assertEqual(res["ok"], 0, res)
        self.assertEqual(res["reason"], "price_seg_broken")


if __name__ == "__main__":
    unittest.main()
