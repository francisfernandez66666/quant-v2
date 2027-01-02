#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""514 BOX-KLINE-PRIMARY: box_kline_export.py 行为测试（假 xtdata 适配器）。

覆盖：导出清单/文件 sha/排序、缺失代码记录、事件缺列 fail-closed、非有限值拒绝、
count=-1 失败回退 500 根分窗、纯 ASCII 与只读负锁。
"""
import csv
import gzip
import hashlib
import io
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import box_kline_export as bke  # noqa: E402


def _bar(day, close, vol=100.0, amount=1000.0):
    """构造一根原始日线元组（开高低收=close，量与额给默认值）。"""
    return (day, close, close, close, close, vol, amount)


class FakeXt:
    """最小 xtdata 适配器：按日期区间与 count 返回字段列表，并记录调用参数。"""

    def __init__(self, bars, events=None, fail_count_minus_one=False):
        self.bars = bars
        self.events = events or {}
        self.fail_count_minus_one = fail_count_minus_one
        self.calls = []

    def get_market_data_ex(self, field_list, stock_list, period, start_time, end_time,
                           count, dividend_type):
        """模拟 get_market_data_ex：按代码返回 OHLCV/time 字段列表。"""
        # 记录调用便于断言 count=-1 与 500 根回退路径
        self.calls.append((stock_list[0], start_time, end_time, count))
        if self.fail_count_minus_one and count == -1:
            raise RuntimeError("count=-1 unsupported")
        code = stock_list[0]
        rows = self.bars.get(code) or []
        rows = [r for r in rows if start_time <= r[0] <= end_time]
        if count and count > 0:
            rows = rows[-count:]
        if not rows:
            return {}
        # 字段形状与 xtdata 字典返回一致（time 用整数 YYYYMMDD）
        return {code: {
            "open": [r[1] for r in rows], "high": [r[2] for r in rows],
            "low": [r[3] for r in rows], "close": [r[4] for r in rows],
            "volume": [r[5] for r in rows], "amount": [r[6] for r in rows],
            "time": [int(r[0]) for r in rows],
        }}

    def get_divid_factors(self, code, start_time="", end_time=""):
        """模拟除权事件查询：未登记代码返回空字典。"""
        if code not in self.events:
            return {}
        return self.events[code]


class TestBoxKlineExport(unittest.TestCase):
    """导出器主链路与 fail-closed 断言集合。"""

    def test_export_manifest_and_files(self):
        """导出清单字段、文件 sha、CSV 排序与事件内容逐项核对。"""
        bars = {
            "000001.SZ": [_bar("20230418", 10.0), _bar("20230419", 11.0)],
            "000002.SZ": [_bar("20230418", 20.0)],
        }
        events = {"000001.SZ": {"ex_date": [20230419], "dividend": [1.0],
                                "bonus_ratio": [0.0], "allot_ratio": [0.0], "allot_price": [0.0]}}
        xt = FakeXt(bars, events)
        with tempfile.TemporaryDirectory() as tmp:
            m = bke.export_kline(tmp, ["000001.SZ", "000002.SZ", "600519.SH"], "20230418", "20230419",
                                 xtdata=xt, box_uid="u1", export_id="exp1",
                                 generated_at="2027-01-02T12:00:00+08:00")
            # 清单核心字段：源=qmt、行数/代码数/日期范围/缺失列表
            self.assertEqual(m["source"], "qmt")
            self.assertEqual(m["rows"], 3)
            self.assertEqual(m["codes"], 2)
            self.assertEqual(m["min_date"], "20230418")
            self.assertEqual(m["max_date"], "20230419")
            self.assertEqual(m["missing_codes"], ["600519.SH"])
            self.assertEqual(m["export_id"], "exp1")
            self.assertEqual(len(m["files"]), 2)
            # 原子写：不得残留 .tmp 文件
            self.assertFalse(os.path.exists(os.path.join(tmp, "manifest.json.tmp")))
            for f in m["files"]:
                path = os.path.join(tmp, f["name"])
                self.assertTrue(os.path.exists(path))
                with open(path, "rb") as fh:
                    self.assertEqual(hashlib.sha256(fh.read()).hexdigest(), f["sha256"])
            # bars 内容：表头 + 按 ts_code/trade_date 升序
            with gzip.open(os.path.join(tmp, "bars_001.csv.gz"), "rb") as fh:
                rows = list(csv.reader(io.StringIO(fh.read().decode("ascii"))))
            self.assertEqual(rows[0], bke.BAR_HEADER)
            self.assertEqual(rows[1][:2], ["000001.SZ", "20230418"])
            self.assertEqual(rows[2][:2], ["000001.SZ", "20230419"])
            self.assertEqual(rows[3][:2], ["000002.SZ", "20230418"])
            # events 内容与 manifest 落盘文档同构
            with gzip.open(os.path.join(tmp, "events.csv.gz"), "rb") as fh:
                ev = list(csv.reader(io.StringIO(fh.read().decode("ascii"))))
            self.assertEqual(ev[0], bke.EVENT_HEADER)
            self.assertEqual(ev[1][:2], ["000001.SZ", "20230419"])
            with open(os.path.join(tmp, "manifest.json"), "r", encoding="ascii") as fh:
                self.assertEqual(json.load(fh), m)

    def test_missing_event_columns_fail_closed(self):
        """事件返回缺 ex_date 列时必须 fail-closed 抛错，不生成半套事件。"""
        xt = FakeXt({"000001.SZ": [_bar("20230418", 10.0)]},
                    {"000001.SZ": {"foo": [1]}})
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(bke.BoxKlineExportError):
                bke.export_kline(tmp, ["000001.SZ"], "20230418", "20230418", xtdata=xt)

    def test_nonfinite_bar_rejected(self):
        """价格 NaN 的 bar 必须被拒绝（不写入非有限数值）。"""
        bad = ("20230418", float("nan"), 10.0, 10.0, 10.0, 100.0, 1000.0)
        xt = FakeXt({"000001.SZ": [bad]})
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(bke.BoxKlineExportError):
                bke.export_kline(tmp, ["000001.SZ"], "20230418", "20230418", xtdata=xt)

    def test_window_fallback_when_count_minus_one_fails(self):
        """count=-1 抛异常时回退到显式 500 根分窗取数并得到同样结果。"""
        bars = {"000001.SZ": [_bar("20230418", 10.0), _bar("20230419", 11.0)]}
        xt = FakeXt(bars, fail_count_minus_one=True)
        with tempfile.TemporaryDirectory() as tmp:
            m = bke.export_kline(tmp, ["000001.SZ"], "20230418", "20230419", xtdata=xt)
            self.assertEqual(m["rows"], 2)
            self.assertTrue(any(c[3] == 500 for c in xt.calls))

    def test_pure_ascii_and_read_only_negative_lock(self):
        """导出器源码必须纯 ASCII，且不含任何下单/撤单/写 datadir 的调用 token。"""
        src = open(bke.__file__, "rb").read()
        self.assertTrue(all(b < 128 for b in src))
        low = src.decode("ascii").lower()
        for tok in ("passorder", "order_stock", "cancel"):
            self.assertNotIn(tok, low)


if __name__ == "__main__":
    unittest.main()
