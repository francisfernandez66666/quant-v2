# -*- coding: utf-8 -*-
"""§SEESAW / §SECTOR-QUADRANT 行为腿（2026-12-08，owner 要求直接开实盘、不跑影子）。

三件事各自可证：
1. **跷跷板状态机**：五状态 + 滞回（进入 band、退出 band×0.6），阈值附近不许每轮翻面；
   两个 turning_* 由斜率触发——它们是最有价值的预警态。
2. **动作矩阵**：攻守池各自的动作必须来自矩阵，而不是散落在代码里的 if；
   `reduce_only` 与 `hold_only` 的区别是前者仍留保护腿。
3. **板块读数**：5/20 日收益中位数、MA20 宽度、成交额占比；样本不足返回 None（不猜）。

为什么单独一个文件：这三条是"读侧/影子外"的判据，混进卖出腿测试会让
"哪一批改动坏了"在失败信息里读不出来。
"""

import importlib.util
import json
import os
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))


def _load_module():
    """按文件路径加载烘焙脚本（它不在包内，只能这样取纯函数）。"""
    path = os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py")
    spec = importlib.util.spec_from_file_location("hr_seesaw_20261208", path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class SeesawStateTest(unittest.TestCase):
    def setUp(self):
        self.m = _load_module()

    def test_band_enters_a_side(self):
        st = self.m._seesaw_state(6.0, 1.0, 0.0, 0.0, "", 2.0, 1.0)
        self.assertEqual(st, "offense_leading")
        st = self.m._seesaw_state(1.0, 6.0, 0.0, 0.0, "", 2.0, 1.0)
        self.assertEqual(st, "defense_leading")

    def test_hysteresis_keeps_the_state_until_the_exit_band(self):
        # 已进攻、差值回到 1.5（< band 但 > band×0.6=1.2）→ 保持，不翻面。
        self.assertEqual(self.m._seesaw_state(2.5, 1.0, 0, 0, "offense_leading", 2.0, 1.0),
                         "offense_leading")
        # 差值掉到 1.0（< 1.2）→ 退出到 balanced。
        self.assertEqual(self.m._seesaw_state(2.0, 1.0, 0, 0, "offense_leading", 2.0, 1.0),
                         "balanced")

    def test_slope_triggers_the_turning_states(self):
        st = self.m._seesaw_state(3.0, 2.5, 0.5, 2.0, "offense_leading", 2.0, 1.0)
        self.assertEqual(st, "turning_to_defense")
        st = self.m._seesaw_state(2.5, 3.0, 2.0, 0.5, "defense_leading", 2.0, 1.0)
        self.assertEqual(st, "turning_to_offense")

    def test_unreadable_pools_stay_balanced(self):
        self.assertEqual(self.m._seesaw_state(None, None, None, None, "", 2.0, 1.0), "balanced")

    def test_action_matrix_is_explicit(self):
        self.assertEqual(self.m._seesaw_actions("defense_leading"), ("reduce_only", "hold_only"))
        self.assertEqual(self.m._seesaw_actions("balanced"), ("normal", "normal"))
        self.assertEqual(self.m._seesaw_actions("offense_leading"), ("normal", "hold_and_t"))


class PoolReturnsTest(unittest.TestCase):
    def setUp(self):
        self.m = _load_module()

    def _stats(self, n, ret20):
        return {"%06d" % i: {"ret5": ret20 / 2.0, "ret20": ret20, "amount": 1.0, "above": True}
                for i in range(n)}

    def test_median_of_the_pool(self):
        stats = self._stats(5, 0.10)
        sector_map = {k: "半导体" for k in stats}
        off5, off20 = self.m._pool_returns(stats, sector_map, {"半导体"})
        self.assertAlmostEqual(off20, 10.0, places=4)
        self.assertAlmostEqual(off5, 5.0, places=4)

    def test_too_few_members_returns_none(self):
        stats = self._stats(2, 0.10)
        sector_map = {k: "半导体" for k in stats}
        self.assertEqual(self.m._pool_returns(stats, sector_map, {"半导体"}), (None, None))


class CodeStatsTest(unittest.TestCase):
    def setUp(self):
        self.m = _load_module()

    def _seq(self, closes):
        rows = [[int(c * 1000), int(c * 1000), int(c * 1000), 100, 1000, 20260101]
                for c in closes]
        return {"scale": 1000, "rows": rows}

    def test_returns_and_breadth(self):
        closes = [10.0] * 20 + [11.0]
        stats = self.m._code_stats({"000001": {"bars_seq": self._seq(closes)}})
        self.assertIn("000001", stats)
        self.assertAlmostEqual(stats["000001"]["ret5"], 11.0 / 10.0 - 1.0, places=6)
        self.assertTrue(stats["000001"]["above"])

    def test_short_series_is_skipped_not_guessed(self):
        stats = self.m._code_stats({"000001": {"bars_seq": self._seq([10.0] * 10)}})
        self.assertEqual(stats, {})


if __name__ == "__main__":
    unittest.main()
