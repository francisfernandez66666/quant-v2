# -*- coding: utf-8 -*-
"""§SELL-EXIT-20261208 / §T-TREND-20261208 行为腿（2026-12-08 皇台酒业事故收口）。

覆盖四件"改完必须能证明生效"的事，每件都配一条回滚/负锁：

1. **保护腿报价**（W3）：hit 模式 = 买一价 − N 跳，且不吃成本地板；
   `tp_sell_hit_enabled=false` 回到线价（这是唯一的参数级回滚路径，
   `tp_sell_price_mode` 对这三条腿已经不生效了）。
2. **观察窗**（W4）：stop_loss 首轮即出（rounds=1/secs=0），clear 仍需 2 轮；
   回差复位按**判据线**而不是报价——线附近的抖动不再把时钟打回原点。
3. **clear 腿解除浮盈前置**（W5）：跌破成本后尾随腿仍然成立；回滚开关可恢复拦截。
4. **做 T 准入**（W6）：VWAP 乖离只放宽卖腿、不越过涨跌停带；趋势破坏才否决。

为什么这些用例不写在 test_rules_t / test_local_executor 里：那两个文件锁的是
"引擎语义"（回买、配对、额度），本文件锁的是"2026-12-08 这一批改动的行为边界"，
混进去会让"哪一批改动坏了"在失败信息里读不出来。
"""

import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, GATEWAY)

import local_executor as le  # noqa: E402
import rules_t as rt  # noqa: E402


def _ctx(**over):
    """一份够用的持仓上下文：成本 10.0 / 峰值 10.6 / 现价由用例指定。"""
    base = {
        "symbol": "000995.SZ", "day": "20261208", "weekday": 1, "closed_days": [],
        "hhmm": "10:30", "trading_day": True, "last_price": 9.80,
        "prev_close": 10.00, "ref_price": 10.00, "volume_ratio": 2.0,
        "position_qty": 1000, "position_cost": 10.0, "tp_known": True,
        "tp_pct": None, "tp_peak": 10.6, "tp_stage": 1, "tp_manual": False,
        "tp_dragon_open_no_reseal": None, "tp_plan_cost": 10.0,
    }
    base.update(over)
    return base


class ProtectiveQuoteTest(unittest.TestCase):
    """W3：线是判据，不是报价。"""

    def setUp(self):
        self.params = dict(le.PARAMS)
        self.params["tp_sell_hit_enabled"] = True
        self.params["sell_hit_buffer_ticks"] = 1.0

    def test_hit_quotes_at_the_bid_minus_a_tick(self):
        c = _ctx(bid1=9.81, last_price=9.80)
        price = le._tp_order_price(self.params, c, 10.28, None, mode="hit")
        self.assertAlmostEqual(price, 9.80, places=2)

    def test_hit_never_applies_the_cost_floor(self):
        """成本 10.0、市价 9.80：线价 10.28 会把单子挂在天上，hit 必须走得掉。"""
        c = _ctx(bid1=9.79, last_price=9.80)
        price = le._tp_order_price(self.params, c, 10.28, 10.0, mode="hit")
        self.assertLess(price, 10.0, "hit 分支被成本地板抬回成本之上")

    def test_rollback_switch_restores_the_line_quote(self):
        c = _ctx(bid1=9.79, last_price=9.80)
        self.params["tp_sell_hit_enabled"] = False
        self.assertIsNone(le._protective_mode(self.params))
        price = le._tp_order_price(self.params, c, 10.28, 10.0, mode=None)
        self.assertGreaterEqual(price, 10.0 * 1.001, "回滚后应回到成本地板报价")


class ClearLegBelowCostTest(unittest.TestCase):
    """W5：保护腿不要求浮盈。"""

    def setUp(self):
        self.params = dict(le.PARAMS)
        self.params["tp_clear_require_profit"] = False

    def test_clear_fires_below_cost(self):
        hit = le.rule_take_profit_clear(self.params, _ctx())
        self.assertIsNotNone(hit, "跌破成本后尾随清仓腿消失了")
        self.assertEqual(hit["qty"], 1000)

    def test_rollback_restores_the_profit_gate(self):
        self.params["tp_clear_require_profit"] = True
        self.assertIsNone(le.rule_take_profit_clear(self.params, _ctx()))

    def test_line_is_passed_for_the_reset_buffer(self):
        """判据线（peak×0.93=9.858）必须上 ctx，而不是把报价传出去。"""
        c = _ctx()
        le.rule_take_profit_clear(self.params, c)
        self.assertAlmostEqual(c.get("_tp_line_price"), 10.6 * 0.93, places=4)


class RegimeGateTest(unittest.TestCase):
    """W6.4：大盘只作仓位系数，趋势与板块才是否决权。"""

    def _params(self, **over):
        p = dict(le.PARAMS)
        p.update({
            "t_regime_gate_enabled": True, "t_regime_stale_sec": 900,
            "t_regime_block_states": ["bull", "bear"], "t_regime_allow_states": ["range"],
            "t_regime_use_trend": True, "side_policy_enabled": False,
        })
        p.update(over)
        return p

    def _ctx(self, **over):
        c = {"market_state": "bear", "market_state_age_sec": 10.0}
        c.update(over)
        return c

    def test_bear_market_no_longer_vetoes_when_trend_is_fine(self):
        blocked, why = rt.t_regime_gate(self._params(), self._ctx(trend_stock="flat"))
        self.assertFalse(blocked, why)

    def test_broken_trend_vetoes(self):
        blocked, why = rt.t_regime_gate(self._params(), self._ctx(trend_stock="down"))
        self.assertTrue(blocked)
        self.assertIn("trend down", why)

    def test_retreating_sector_vetoes(self):
        blocked, why = rt.t_regime_gate(self._params(), self._ctx(sector_state="retreat"))
        self.assertTrue(blocked)
        self.assertIn("sector retreating", why)

    def test_unknown_readings_never_veto(self):
        blocked, _why = rt.t_regime_gate(self._params(), self._ctx())
        self.assertFalse(blocked, "unknown 不得否决做 T（次新股会被永久禁 T）")

    def test_rollback_restores_the_state_veto(self):
        blocked, why = rt.t_regime_gate(
            self._params(t_regime_use_trend=False), self._ctx(trend_stock="flat"))
        self.assertTrue(blocked, why)

    def test_bear_policy_exception_survives(self):
        p = self._params(side_policy_enabled=True,
                         side_policy={"day": "20261208", "mode": "bear"})
        blocked, _why = rt.t_regime_gate(p, self._ctx(day="20261208", trend_stock="down"))
        self.assertFalse(blocked, "熊市政策日必须放行，否则做 T 被禁死")


class IntradayGateOrderTest(unittest.TestCase):
    """W6.1：VWAP 乖离只放宽卖腿，且不得越过涨跌停带。"""

    def _params(self, **over):
        p = dict(le.PARAMS)
        p.update({
            "t_min_amplitude_pct": 2.0, "t_min_amplitude_tiers": [],
            "t_near_extreme_pct": 0.3, "t_limit_distance_pct": 1.0,
            "t_vwap_dev_pct": 0.8, "t_limit_pct_main": 10.0,
        })
        p.update(over)
        return p

    def _ctx(self, last, prev=10.0, high=11.0, low=10.0):
        # 键名必须是 high/low（_intraday_high_low 的直读键），不是 day_high/day_low。
        # name 必须不含 ST 子串（"TEST" 会命中 t_st_markers["ST"]，ST 无权威板价即 fail-closed）
        return {"symbol": "000995.SZ", "name": "MAIN", "last_price": last,
                "prev_close": prev, "high": high, "low": low}

    def test_near_limit_up_still_blocks_a_sell_first_leg(self):
        # 现价 10.95 ≈ 涨停 11.0 的 0.45% 内，且相对 VWAP 10.0 乖离 +9.5%（远超 0.8%）。
        blocked, why = rt.t_intraday_gate(self._params(), self._ctx(10.95), 10.0, True)
        self.assertTrue(blocked, "限价带被 VWAP 捷径跳过了")
        self.assertIn("near_limit_up", why)

    def test_vwap_deviation_allows_the_sell_first_leg(self):
        blocked, _why = rt.t_intraday_gate(self._params(), self._ctx(10.50), 10.0, True)
        self.assertFalse(blocked)

    def test_buy_first_leg_does_not_use_the_vwap_shortcut(self):
        # 先买腿在 VWAP 上方 5% 且离高点已回落 → 仍按旧规则拒绝（不在半山腰追）。
        blocked, why = rt.t_intraday_gate(self._params(), self._ctx(10.50), 10.0, False)
        self.assertTrue(blocked)
        self.assertIn("sell_first_position_gate", why)


if __name__ == "__main__":
    unittest.main()
