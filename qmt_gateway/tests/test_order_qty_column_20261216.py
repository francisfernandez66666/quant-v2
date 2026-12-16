# -*- coding: utf-8 -*-
"""test_order_qty_column_20261216.py — §ORDER-QTY（2026-12-16）委托量列与持仓量负锁。

钉住方案 §3.B / §6.1 的三条：
  1. Stock 委托表头（委托量 + 成交数量）⇒ 已成交行 order_qty=3000、qty=3000；
  2. 已撤行（委托量=300、成交数量=0）⇒ 上行 qty=300（F-2 主修：委托数量不再被成交数量抢走）；
  3. PositionStatics 表头（当前拥股，无委托量列）⇒ qty 仍是持仓量（负锁：不把持仓量换成下单量）。
"""
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import broker_reads as br  # noqa: E402
import report_uplink as up  # noqa: E402

NOW = 1797386760.0


class _OkOpener:
    def __init__(self):
        self.calls = []

    def __call__(self, url, token, body):
        self.calls.append((url, token, json.loads(body.decode("utf-8"))))
        return 200


def _write(tmp, name, body):
    export_dir = os.path.join(tmp, "exports")
    os.makedirs(export_dir, exist_ok=True)
    path = os.path.join(export_dir, name)
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(body)
    return export_dir, path


def _uplink(tmp, export_dir):
    cfg = os.path.join(tmp, "config.xt.json")
    with open(cfg, "w", encoding="utf-8") as fh:
        json.dump({
            "token": "FAKE-TOKEN-0123456789", "user_id": "u_leg01",
            "report_url": "http://127.0.0.1:1",
            "uplink_export_roots": [export_dir],
            "uplink_state_dir": tmp,
            "uplink_shadow_mode": "legacy_sqlite",
            "uplink_shadow_db": os.path.join(tmp, "missing_shadow.db"),
        }, fh)
    return up.ReportUplink(cfg, now_fn=lambda: NOW, opener=_OkOpener())


class TestOrderQtyColumn(unittest.TestCase):
    def test_stock_order_header_maps_order_qty_and_fill_qty(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        header = "代码,委托号,委托状态,买卖标志,价格,委托量,成交数量,委托日期,委托时间\n"
        _dir, path = _write(tmp.name, "委托-20261216.csv",
                            header + "600519,7701,已成,买入,10.0,3000,3000,20261216,09:31:00\n")
        res = br.parse_orders(path)
        self.assertEqual(res.state, br.STATE_OK)
        row = res.rows[0]
        self.assertEqual(row["order_qty"], 3000)
        self.assertEqual(row["qty"], 3000)

    def test_cancelled_row_uploads_entrust_qty_not_zero_fill_qty(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        header = "代码,委托号,委托状态,买卖标志,价格,委托量,成交数量,委托日期,委托时间\n"
        export_dir, _path = _write(
            tmp.name, "委托-20261216.csv",
            header + "600519,7701,已撤,买入,10.0,300,0,20261216,09:31:00\n")
        u = _uplink(tmp.name, export_dir)
        events = u._build_order_events()
        self.assertEqual(len(events), 1)
        self.assertEqual(events[0]["qty"], 300, "已撤行上行 qty 必须是委托量 300，不是成交数量 0")
        self.assertNotIn("row_without_order_qty", [s["reason"] for s in u.skips])

    def test_position_statics_header_keeps_holding_qty(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        header = "证券代码,证券名称,当前拥股,可用数量,成本价\n"
        _dir, path = _write(tmp.name, "持仓-20261216.csv",
                            header + "600519,贵州茅台,500,400,9.52\n")
        res = br.parse_positions(path)
        self.assertEqual(res.state, br.STATE_OK)
        row = res.rows[0]
        self.assertEqual(row["qty"], 500, "持仓腿 qty 必须仍是当前拥股（不受 order_qty 影响）")
        self.assertNotIn("order_qty", row)


if __name__ == "__main__":
    unittest.main()
