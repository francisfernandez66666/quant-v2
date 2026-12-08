# -*- coding: utf-8 -*-
"""W11.5 分时做 T cap 行为腿（owner 2026-12-08 22:4x 裁决「启用分时」）。

真源四键已齐（carrier_knobs.go -> derive -> params -> DEFAULT_PARAMS），
此前 rules_t.py 不消费：参数烘了却不生效，正是 S4 警告的"看起来生效"。
本批把三处消费接上：单票帽防守 40 / 日内额度防守 40 进攻 20，
缺键回落统一值（旧载体字节行为不变）。

负锁：
  - 三态取值正确（defensive/offensive/neutral）；
  - 缺键/非正读数回落统一值，不许因分时键缺失而放宽；
  - helper 不改任何闸门判定，纯额度查询。
"""

import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
sys.path.insert(0, GATEWAY)

import rules_t as rt  # noqa: E402


class PoolPctTest(unittest.TestCase):
    def setUp(self):
        self.params = {
            "t_carrier_cap_pct": 30.0,
            "t_carrier_cap_pct_defensive": 40.0,
            "t_sell_cap_offensive": 20.0,
            "t_sell_cap_defensive": 40.0,
            "t_intraday_sell_cap_total_pct": 20.0,
        }

    def test_per_name_cap_defensive_vs_offensive(self):
        # 单票帽：防守用专属 40，进攻/neutral 回落统一 30
        self.assertEqual(rt._t_pool_pct(
            self.params, {"pool": "defensive"},
            "t_carrier_cap_pct", "t_carrier_cap_pct_defensive", "t_carrier_cap_pct"), 40.0)
        self.assertEqual(rt._t_pool_pct(
            self.params, {"pool": "offensive"},
            "t_carrier_cap_pct", "t_carrier_cap_pct_defensive", "t_carrier_cap_pct"), 30.0)
        self.assertEqual(rt._t_pool_pct(
            self.params, {"pool": "neutral"},
            "t_carrier_cap_pct", "t_carrier_cap_pct_defensive", "t_carrier_cap_pct"), 30.0)

    def test_daily_cap_defensive_40_offensive_20(self):
        self.assertEqual(rt._t_pool_pct(
            self.params, {"pool": "defensive"},
            "t_sell_cap_offensive", "t_sell_cap_defensive", "t_intraday_sell_cap_total_pct"), 40.0)
        self.assertEqual(rt._t_pool_pct(
            self.params, {"pool": "offensive"},
            "t_sell_cap_offensive", "t_sell_cap_defensive", "t_intraday_sell_cap_total_pct"), 20.0)

    def test_missing_key_falls_back_unified(self):
        # 旧烘参没有分时键 -> 回落统一值（不改变旧行为）
        p = dict(self.params)
        p.pop("t_carrier_cap_pct_defensive")
        p.pop("t_sell_cap_defensive")
        self.assertEqual(rt._t_pool_pct(
            p, {"pool": "defensive"},
            "t_carrier_cap_pct", "t_carrier_cap_pct_defensive", "t_carrier_cap_pct"), 30.0)
        self.assertEqual(rt._t_pool_pct(
            p, {"pool": "defensive"},
            "t_sell_cap_offensive", "t_sell_cap_defensive", "t_intraday_sell_cap_total_pct"), 20.0)

    def test_nonpositive_key_falls_back(self):
        p = dict(self.params)
        p["t_carrier_cap_pct_defensive"] = 0.0
        p["t_sell_cap_offensive"] = -1.0
        self.assertEqual(rt._t_pool_pct(
            p, {"pool": "defensive"},
            "t_carrier_cap_pct", "t_carrier_cap_pct_defensive", "t_carrier_cap_pct"), 30.0)
        self.assertEqual(rt._t_pool_pct(
            p, {"pool": "offensive"},
            "t_sell_cap_offensive", "t_sell_cap_defensive", "t_intraday_sell_cap_total_pct"), 20.0)

    def test_no_pool_falls_back(self):
        # ctx 没有 pool（老载体/未烘 trend）-> 统一值，不许猜
        self.assertEqual(rt._t_pool_pct(
            self.params, {},
            "t_sell_cap_offensive", "t_sell_cap_defensive", "t_intraday_sell_cap_total_pct"), 20.0)


class WiringTest(unittest.TestCase):
    def test_three_consumption_sites(self):
        src = open(os.path.join(GATEWAY, "rules_t.py"), encoding="utf-8").read()
        # t_sell_cap_gate 用分时
        gate = src.split("def t_sell_cap_gate(", 1)[1].split("\ndef ", 1)[0]
        self.assertIn("_t_pool_pct(", gate)
        self.assertIn('"t_sell_cap_offensive"', gate)
        self.assertIn('"t_sell_cap_defensive"', gate)
        # t_open_qty 两处：单票帽 + 日内额度
        body = src.split("def t_open_qty(", 1)[1].split("\ndef ", 1)[0]
        self.assertEqual(body.count("_t_pool_pct("), 2)
        self.assertIn('"t_carrier_cap_pct_defensive"', body)


if __name__ == "__main__":
    unittest.main()
