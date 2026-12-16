# -*- coding: utf-8 -*-
"""test_order_stamp_20261216.py — §ORDER-STAMP（2026-12-16）委托/成交时间用导出自带日期。

钉住方案 §3.A / §6.1 的六条行为腿：
  1. 行内 date=20261216 + time=09:36:55 ⇒ created_at="2026-12-16 09:36:55"（行内日期优先）；
  2. 行内日期是昨天（today=20261216 时的 20261215）⇒ **照发**真实日期，不 skip、不改写成今天；
     同一行跨轮重放哈希相同不再重发；
  3. 三级兜底：行内 date 缺 → 文件名日期；文件名也无日期 → 退回批次 stamp；
     join_stamp 缺时刻补 00:00:00，日期不可解析才返回空串；
  4. 影子重建 qty 分腿：orders 读 order_qty（委托量）、fills 读 qty（成交数量）；
  5. 影子 decided_at 用行内日期 + time 拼（昨日文件不改成今天）；
  6. _event_hash 对 created_at 不同、其余同形的两笔委托产出不同哈希（跨日不再误去重）。
"""
import datetime
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import broker_reads as br  # noqa: E402
import report_uplink as up  # noqa: E402

# 2026-12-16 10:06:00 CST（与方案取证时刻同点，便于对照 today=20261216）。
NOW = 1797386760.0
BJ = datetime.timezone(datetime.timedelta(hours=8))


class _OkOpener:
    def __init__(self):
        self.calls = []

    def __call__(self, url, token, body):
        self.calls.append((url, token, json.loads(body.decode("utf-8"))))
        return 200


class _StampFixture:
    """临时导出根 + config.xt.json + 可选烘参文件；文件命名/内容由用例注入。"""

    def __init__(self, tmp, files, params=None, shadow_mode="legacy_sqlite"):
        self.tmp = tmp
        self.export_dir = os.path.join(tmp, "exports")
        os.makedirs(self.export_dir, exist_ok=True)
        for name, body in files.items():
            with open(os.path.join(self.export_dir, name), "w", encoding="utf-8") as fh:
                fh.write(body)
        self.params_path = os.path.join(tmp, "local_executor_params.json")
        if params is not None:
            with open(self.params_path, "w", encoding="utf-8") as fh:
                json.dump(params, fh, ensure_ascii=False)
        self.config_path = os.path.join(tmp, "config.xt.json")
        with open(self.config_path, "w", encoding="utf-8") as fh:
            json.dump({
                "token": "FAKE-TOKEN-0123456789",
                "user_id": "u_leg01",
                "report_url": "http://127.0.0.1:1",
                "uplink_export_roots": [self.export_dir],
                "uplink_state_dir": tmp,
                "uplink_shadow_mode": shadow_mode,
                "uplink_shadow_db": os.path.join(tmp, "missing_shadow.db"),
                "uplink_params_file": self.params_path,
            }, fh)

    def uplink(self, opener=None):
        return up.ReportUplink(self.config_path, now_fn=lambda: NOW,
                               opener=opener or _OkOpener())


ORDER_HEADER = "代码,委托号,委托状态,买卖标志,价格,委托量,成交数量,委托日期,委托时间,投资备注\n"


class TestOrderStampDate(unittest.TestCase):
    def test_inline_date_wins(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        body = ORDER_HEADER + "600519,7701,已报,买入,10.0,300,0,20261216,09:36:55,\n"
        fx = _StampFixture(tmp.name, {"委托-20261216.csv": body})
        events = fx.uplink()._build_order_events()
        self.assertEqual(len(events), 1)
        self.assertEqual(events[0]["created_at"], "2026-12-16 09:36:55")

    def test_yesterday_export_sent_with_real_date_not_skipped(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        # 行内日期是昨天，文件名叫今天：以行内日期为准且照发，不 skip。
        body = ORDER_HEADER + "600519,7701,已报,买入,10.0,300,0,20261215,09:36:55,\n"
        fx = _StampFixture(tmp.name, {"委托-20261216.csv": body})
        opener = _OkOpener()
        u = fx.uplink(opener)
        r1 = u.run_once(types=("order",))
        self.assertEqual(r1["sent"], 1)
        orders = [c[2] for c in opener.calls if c[2].get("type") == "order"]
        self.assertEqual(orders[0]["created_at"], "2026-12-15 09:36:55",
                         "昨日行必须照发真实日期（不 skip、不改写成今天）")
        self.assertNotIn("stale_day", [s["reason"] for s in u.skips])
        # 跨轮重放同一行：同哈希，去重账吃掉，不再发。
        r2 = fx.uplink(opener).run_once(types=("order",))
        self.assertEqual(r2["sent"], 0)
        self.assertGreaterEqual(r2["skipped_dupe"], 1)

    def test_fallback_filename_then_stamp_and_join_stamp_semantics(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        # 无 date 列 ⇒ 文件名日期兜底。
        no_date_col = ("代码,委托号,委托状态,买卖标志,价格,委托量,成交数量,委托时间,投资备注\n"
                       "600519,7701,已报,买入,10.0,300,0,09:36:55,\n")
        fx = _StampFixture(tmp.name, {"委托-20261215.csv": no_date_col})
        ev = fx.uplink()._build_order_events()[0]
        self.assertEqual(ev["created_at"], "2026-12-15 09:36:55")

        tmp2 = tempfile.TemporaryDirectory()
        self.addCleanup(tmp2.cleanup)
        # 文件名与行内都没有日期 ⇒ 退回 stamp（批次时刻，旧行为）。
        fx2 = _StampFixture(tmp2.name, {"委托.csv": no_date_col})
        path = os.path.join(fx2.export_dir, "委托.csv")
        mtime = datetime.datetime(2026, 12, 16, 10, 6, tzinfo=BJ).timestamp()
        os.utime(path, (mtime, mtime))
        ev2 = fx2.uplink()._build_order_events()[0]
        self.assertEqual(ev2["created_at"], up._iso_beijing(mtime))

        # join_stamp：缺时刻补 00:00:00；日期不可解析才返回空串。
        self.assertEqual(br.join_stamp("20261215", ""), "2026-12-15 00:00:00")
        self.assertEqual(br.join_stamp("2026-12-15", "9:36:55"), "2026-12-15 09:36:55")
        self.assertEqual(br.join_stamp("bad", "09:36:55"), "")


class TestShadowStampAndQty(unittest.TestCase):
    def _params(self, day):
        return {"params": {
            "signal_codes": {"take_profit": "TP"},
            "tp_plan": {day: {"600519": {"cost": 9.5}}},
        }}

    def test_orders_leg_reads_order_qty(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        body = (ORDER_HEADER +
                "600519,7701,已报,买入,10.0,300,100,20261215,09:37:15,"
                "v24-ltp-rb1-TP600519\n")
        fx = _StampFixture(tmp.name, {"委托-20261215.csv": body},
                           params=self._params("20261215"),
                           shadow_mode="reconstruct")
        events = fx.uplink()._build_shadow_reconstructed()
        self.assertEqual(len(events), 1)
        row = events[0]["shadow"][0]
        self.assertEqual(row["qty"], 300, "orders 腿影子 qty 必须取委托量 order_qty")
        self.assertEqual(row["kind"], "take_profit")
        self.assertEqual(row["day"], "20261215")
        # 影子 decided_at 用行内日期 + time 拼（昨日文件不改写成今天）。
        self.assertEqual(row["decided_at"], "2026-12-15T09:37:15+08:00")

    def test_fills_leg_reads_fill_qty(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        body = ("代码,委托号,买卖标志,成交均价,委托量,成交数量,成交金额,成交日期,成交时间,"
                "成交编号,投资备注\n"
                "600519,7701,买入,10.0,300,100,1000.0,20261215,09:37:15,T9001,"
                "v24-ltp-rb1-TP600519\n")
        fx = _StampFixture(tmp.name, {"成交-20261215.csv": body},
                           params=self._params("20261215"),
                           shadow_mode="reconstruct")
        events = fx.uplink()._build_shadow_reconstructed()
        self.assertEqual(len(events), 1)
        row = events[0]["shadow"][0]
        self.assertEqual(row["qty"], 100, "fills 腿影子 qty 必须取成交数量 qty")
        self.assertEqual(row["decided_at"], "2026-12-15T09:37:15+08:00")


class TestOrderHashCrossDay(unittest.TestCase):
    def test_same_order_different_date_hashes_differently(self):
        base = {
            "type": "order", "user_id": "u_leg01", "order_id": "7701",
            "code": "600519.SH", "side": "买入", "status": "已报", "price": 10.0,
            "qty": 300, "signal_id": "", "reason": "", "remark": "",
            "signal_price": 0.0, "at": "2026-12-16T10:06:00+08:00",
        }
        a = dict(base, created_at="2026-12-15 09:36:55")
        b = dict(base, created_at="2026-12-16 09:36:55")
        self.assertNotEqual(up._event_hash(a), up._event_hash(b),
                            "created_at 必须留在订单哈希里（跨日不再误去重）")


if __name__ == "__main__":
    unittest.main()
