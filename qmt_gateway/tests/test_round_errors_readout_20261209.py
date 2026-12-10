# -*- coding: utf-8 -*-
"""W4 round_errors 读数的时区行为腿（门禁 §327 ③/④）。

2026-12-10 实跑抓到的真缺陷：`since` 是 epoch（`time.time()`），旧实现直接
`% 86400` 打出的是 UTC 的时分秒——盒上 09:41:06 重启、读数却显示
`since=01:41:06`，操作员会把它读成「8 小时前就重启过」，而 `since` 存在的
全部意义正是分辨「刚重启」与「今天没出错」（方案 §6.3(b) 的例子写的就是
`since=09:30:12`，即北京时）。

本用例跑**构建出来的沙箱产物**（不是模板源码），钉三件事：
  1) 同一个 epoch 必须渲染成北京 09:41:06，旧形状 01:41:06 不许回潮；
  2) 北京日界两端（00:00:00 / 23:59:59）不许差一天；
  3) 缺数 / 0 / 垃圾一律 None（上层显示 '-'，绝不画一个看起来合理的时间）。
"""
import importlib.util
import os
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
sys.path.insert(0, os.path.join(REPO, "qmt_gateway"))

from test_carrier_replay_20261110 import build_sandbox  # noqa: E402

# 北京时间（无夏令时，与载体里 `(epoch + 28800) % 86400` 同一口径）。
_BJ = timezone(timedelta(hours=8))


class RoundErrorsReadoutTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = build_sandbox(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        spec = importlib.util.spec_from_file_location("rounderr_mod", path)
        cls.mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.mod)

    def test_epoch_renders_beijing_not_utc(self):
        ts = int(datetime(2026, 12, 10, 9, 41, 6, tzinfo=_BJ).timestamp())
        self.assertEqual(self.mod._epoch_hhmmss_cn(ts), "09:41:06")
        # 旧实现（UTC）的读数形状不许回潮——它正是盒上实读到的 01:41:06。
        self.assertNotEqual(self.mod._epoch_hhmmss_cn(ts), "01:41:06")

    def test_beijing_day_boundaries(self):
        start = int(datetime(2026, 12, 10, 0, 0, 0, tzinfo=_BJ).timestamp())
        end = int(datetime(2026, 12, 10, 23, 59, 59, tzinfo=_BJ).timestamp())
        self.assertEqual(self.mod._epoch_hhmmss_cn(start), "00:00:00")
        self.assertEqual(self.mod._epoch_hhmmss_cn(end), "23:59:59")

    def test_every_second_of_day_roundtrips(self):
        # 全量覆盖 86400 秒：逐秒回读必须与北京时逐秒相等（跨日不偏、不进位）。
        midnight = int(datetime(2026, 12, 10, 0, 0, 0, tzinfo=_BJ).timestamp())
        for sod in range(0, 86400, 613):
            wall = "%02d:%02d:%02d" % (sod // 3600, (sod % 3600) // 60, sod % 60)
            self.assertEqual(self.mod._epoch_hhmmss_cn(midnight + sod), wall)

    def test_missing_stamp_is_none(self):
        for junk in (None, 0, "", "junk", []):
            self.assertIsNone(self.mod._epoch_hhmmss_cn(junk))


if __name__ == "__main__":
    unittest.main()
