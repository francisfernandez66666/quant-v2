#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""514 BOX-KLINE-PRIMARY: box_kline_download_probe_gz.py 行为测试（合成 .DAT 夹具）。

覆盖：.DAT 8 字节头 + 64 字节记录解析、坏长度/零记录拒绝、覆盖探针五类失败分支与
主入口判读锚点（OK/FAIL 与退出码）。
"""
import contextlib
import datetime
import importlib.util
import io
import os
import struct
import sys
import tempfile
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
SPEC = importlib.util.spec_from_file_location(
    "box_kline_probe", os.path.join(REPO, "scripts", "box_kline_download_probe_gz.py"))
probe_mod = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(probe_mod)


def _dat_bytes(days):
    """按真实 QMT .DAT 口径构造测试字节：8 字节文件头 + 每交易日 64 字节记录。"""
    out = bytearray(bytes.fromhex("feffffffffffff7f"))
    bj = datetime.timezone(datetime.timedelta(hours=8))
    for d in days:
        rec = bytearray(64)
        # 真实 QMT：offset0 = 北京零点 epoch 秒；OHLC int32 千分位；量/额 uint32
        epoch = int(datetime.datetime.strptime(d, "%Y%m%d").replace(tzinfo=bj).timestamp())
        struct.pack_into("<I", rec, 0, epoch)
        struct.pack_into("<i", rec, 4, 10000)
        struct.pack_into("<i", rec, 8, 10100)
        struct.pack_into("<i", rec, 12, 9900)
        struct.pack_into("<i", rec, 16, 10050)
        struct.pack_into("<I", rec, 24, 28825)
        struct.pack_into("<I", rec, 32, 123456)
        out.extend(rec)
    return bytes(out)


class TestBoxKlineProbe(unittest.TestCase):
    """探针核心函数与主入口断言集合。"""

    def _mk(self, tmp, layout):
        """在临时目录下按相对路径批量写合成 .DAT 文件。"""
        for rel, days in layout.items():
            p = os.path.join(tmp, rel)
            os.makedirs(os.path.dirname(p), exist_ok=True)
            with open(p, "wb") as fh:
                fh.write(_dat_bytes(days))

    def test_parse_dat(self):
        """正常 .DAT 解析出首日/末日/记录数。"""
        with tempfile.TemporaryDirectory() as tmp:
            p = os.path.join(tmp, "600519.DAT")
            with open(p, "wb") as fh:
                fh.write(_dat_bytes(["20230418", "20230419", "20230420"]))
            first, last, n = probe_mod.parse_dat_file(p)
            self.assertEqual((first, last, n), ("20230418", "20230420", 3))

    def test_parse_bad_length_raises(self):
        """长度非 64 字节整数倍或零记录必须抛 DatParseError。"""
        with self.assertRaises(probe_mod.DatParseError):
            probe_mod.parse_dat_bytes(b"\x00" * 9)
        with self.assertRaises(probe_mod.DatParseError):
            probe_mod.parse_dat_bytes(b"\x00" * 8)  # zero records

    def test_probe_ok(self):
        """两票覆盖窗口时探针判 OK 且 min_bars 正确。"""
        with tempfile.TemporaryDirectory() as tmp:
            self._mk(tmp, {
                "86400/SH/600519.DAT": ["20230418", "20230419"],
                "86400/SZ/000001.DAT": ["20230418", "20230419"],
            })
            res = probe_mod.probe(tmp, ["600519.SH", "000001.SZ"], "20230418", "20230419",
                                  ["20230418", "20230419"])
            self.assertTrue(res["ok"], res)
            self.assertEqual(res["min_bars"], 2)
            self.assertEqual(res["missing"], [])

    def test_probe_fail_branches(self):
        """缺票/条数不足/末日不齐三类缺失必须逐项入账并判 FAIL。"""
        with tempfile.TemporaryDirectory() as tmp:
            self._mk(tmp, {
                "86400/SH/600519.DAT": ["20230418"],
                "86400/SZ/000001.DAT": ["20230418", "20230419"],
            })
            res = probe_mod.probe(tmp, ["600519.SH", "000001.SZ", "300001.SZ"],
                                  "20230418", "20230419", ["20230418", "20230419"])
            self.assertFalse(res["ok"])
            self.assertEqual(len(res["short"]), 1)
            self.assertEqual(len(res["stale_last"]), 1)
            self.assertEqual(res["missing"], ["300001.SZ"])

    def test_main_anchor(self):
        """主入口输出 OK/FAIL 锚点且退出码分别为 0/2。"""
        with tempfile.TemporaryDirectory() as tmp:
            self._mk(tmp, {"86400/SH/600519.DAT": ["20230418", "20230419"]})
            buf = io.StringIO()
            with contextlib.redirect_stdout(buf):
                rc = probe_mod.main(["--datadir", tmp, "--codes", "600519.SH",
                                     "--start", "20230418", "--end", "20230419",
                                     "--min-open-days", "2"])
            self.assertEqual(rc, 0)
            self.assertIn("BOX_KLINE_DOWNLOAD_PROBE OK codes=1 min_bars=2 open_days=2 missing=0",
                          buf.getvalue())
            # 开市日要求 5 天而实际 2 根 → FAIL 锚点 + 非零退出
            buf2 = io.StringIO()
            with contextlib.redirect_stdout(buf2):
                rc2 = probe_mod.main(["--datadir", tmp, "--codes", "600519.SH",
                                      "--start", "20230418", "--end", "20230419",
                                      "--min-open-days", "5"])
            self.assertEqual(rc2, 2)
            self.assertIn("BOX_KLINE_DOWNLOAD_PROBE FAIL", buf2.getvalue())


if __name__ == "__main__":
    unittest.main()
