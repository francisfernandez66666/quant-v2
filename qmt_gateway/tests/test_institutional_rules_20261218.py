# test_institutional_rules_20261218.py — §365 P3 A组+ B3 规则层行为锁（2026-12-18）。
#
# 覆盖 A1 保本锁利 / A2 ATR 回吐带 / A3 放量冲高止盈 / B3 波动自适应早减
# 的开/关两态、武装门槛、legacy 跳过、缺读数回落旧线。
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
sys.path.insert(0, GATEWAY)

import local_executor as lex  # noqa: E402

DAY = "20261218"


def base_ctx(**over):
    c = {
        "symbol": "600000.SH", "day": DAY, "weekday": 4, "closed_days": [],
        "hhmm": "10:30", "trading_day": True,
        "last_price": 10.0, "prev_close": 10.0, "ref_price": 10.0,
        "volume_ratio": 1.0, "position_qty": 1000,
        "position_cost": 10.0, "tp_plan_cost": 10.0,
        "tp_known": True, "tp_pct": None, "tp_peak": 10.0,
        "tp_stage": 0, "tp_manual": False,
    }
    c.update(over)
    return c


def bars(high=10.2, low=9.8, close=10.0, n=4):
    rows = [{"high": high, "low": low, "close": close} for _ in range(n)]
    return rows


class InstRulesBase(unittest.TestCase):
    def setUp(self):
        self.p = dict(lex.PARAMS)

    def tearDown(self):
        pass


class A1BreakevenTest(InstRulesBase):
    def test_off_keeps_old_stop_line(self):
        c = base_ctx(last_price=10.03, tp_peak=10.5)
        self.assertIsNone(lex.rule_stop_loss(self.p, c))

    def test_on_armed_lifts_stop_line_to_cost_plus_extra(self):
        # 显式关水位否决：本用例锁的是保本线抬升（last 在水上，默认新开会 veto）。
        p = dict(self.p, stop_breakeven_enabled=True,
                 stop_breakeven_arm_pct=2.0, stop_breakeven_extra_pp=0.5,
                 protective_waterline_enabled=False)
        c = base_ctx(last_price=10.03, bid1=10.02, tp_peak=10.5)
        hit = lex.rule_stop_loss(p, c)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "stop_loss")
        self.assertAlmostEqual(c["_tp_line_price"], 10.05, places=4)

    def test_not_armed_and_legacy_keep_old_line(self):
        p = dict(self.p, stop_breakeven_enabled=True,
                 stop_breakeven_arm_pct=2.0, stop_breakeven_extra_pp=0.5)
        self.assertIsNone(lex.rule_stop_loss(
            p, base_ctx(last_price=10.03, tp_peak=10.1)))
        # §LEGACY-POSITION-REMOVED（2026-12-29）：legacy_position_codes 不再豁免，
        # 塞进 params 也按已武装的新保本线处理（负锁）。
        p2 = dict(p, legacy_position_codes=["600000"],
                  protective_waterline_enabled=False)
        hit = lex.rule_stop_loss(
            p2, base_ctx(last_price=10.03, tp_peak=10.5))
        self.assertIsNotNone(hit)

    def test_independent_of_stop_loss_adaptive_switch(self):
        p = dict(self.p, stop_breakeven_enabled=True,
                 stop_breakeven_arm_pct=2.0, stop_breakeven_extra_pp=0.5,
                 stop_loss_adaptive_enabled=False,
                 protective_waterline_enabled=False)
        c = base_ctx(last_price=10.03, tp_peak=10.5)
        self.assertIsNotNone(lex.rule_stop_loss(p, c))

    def test_zero_arm_or_zero_extra_behavior(self):
        p = dict(self.p, stop_breakeven_enabled=True,
                 stop_breakeven_arm_pct=0.0, stop_breakeven_extra_pp=0.5)
        self.assertIsNone(lex.rule_stop_loss(
            p, base_ctx(last_price=10.03, tp_peak=10.5)))
        p2 = dict(self.p, stop_breakeven_enabled=True,
                  stop_breakeven_arm_pct=2.0, stop_breakeven_extra_pp=0.0)
        c = base_ctx(last_price=9.99, tp_peak=10.5)
        hit = lex.rule_stop_loss(p2, c)
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(c["_tp_line_price"], 10.0, places=4)


class A2TrailBandTest(InstRulesBase):
    def _p(self, **over):
        p = dict(self.p, tp_trail_atr_enabled=True,
                 tp_trail_atr_bars=3, tp_trail_atr_mult=0.5,
                 tp_trail_atr_floor_pct=0.0, tp_trail_atr_arm_pct=3.0)
        p.update(over)
        return p

    def test_off_keeps_default_band(self):
        # 关保护线后走 4% 回吐线：peak=11, last=10.60 -> retr=3.64% <4% => 不触发。
        p0 = dict(self.p, tp_profit_protect_enabled=False)
        c = base_ctx(position_cost=10.0, tp_peak=11.0,
                     last_price=10.60, tp_pct=None)
        self.assertIsNone(lex.rule_take_profit(p0, c))

    def test_on_armed_uses_atr_band(self):
        # bars tr=0.4/close=10 => 4%；mult 0.5 => band 2%；last=10.70 -> retr 2.73% >= 2
        p = self._p()
        c = base_ctx(last_price=10.70, tp_peak=11.0, bars_closed=bars())
        hit = lex.rule_take_profit(p, c)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit")
        self.assertAlmostEqual(lex._tp_trail_band(
            p, c, 10.0, 11.0, 4.0), 2.0, places=4)

    def test_not_armed_missing_vol_or_legacy_falls_back(self):
        p = self._p()
        c = base_ctx(last_price=10.70, tp_peak=10.2, bars_closed=bars())
        self.assertIsNone(lex.rule_take_profit(p, c))
        c2 = base_ctx(last_price=10.70, tp_peak=11.0)
        self.assertAlmostEqual(
            lex._tp_trail_band(p, c2, 10.0, 11.0, 4.0), 4.0, places=4)
        p2 = dict(p, legacy_position_codes=["600000"])
        # §LEGACY-POSITION-REMOVED（2026-12-29）：legacy 不再回退旧带宽，统一走 ATR 带。
        self.assertAlmostEqual(
            lex._tp_trail_band(p2, c, 10.0, 11.0, 4.0), 2.0, places=4)

    def test_floor_widens_and_clear_leg_uses_band(self):
        p = self._p(tp_trail_atr_mult=0.1, tp_trail_atr_floor_pct=1.5)
        c = base_ctx(last_price=10.70, tp_peak=11.0, bars_closed=bars())
        self.assertAlmostEqual(
            lex._tp_trail_band(p, c, 10.0, 11.0, 4.0), 1.5, places=4)
        c2 = base_ctx(last_price=10.75, tp_peak=11.0, tp_stage=1,
                      bars_closed=bars())
        p3 = self._p()
        hit = lex.rule_take_profit_clear(p3, c2)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit_clear")
        self.assertAlmostEqual(c2["_tp_line_price"], 11.0 * 0.98, places=3)


class A3BlowoffTest(InstRulesBase):
    def _p(self, **over):
        p = dict(self.p, tp_blowoff_enabled=True, tp_blowoff_vol_ratio=2.0,
                 tp_blowoff_retr_pct=2.0, tp_blowoff_min_profit_pct=1.0)
        p.update(over)
        return p

    def test_on_triggers_half_with_blowoff_line(self):
        p = self._p()
        c = base_ctx(last_price=10.70, tp_peak=11.0, volume_ratio=2.5)
        hit = lex.rule_take_profit(p, c)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit")
        self.assertEqual(hit["qty"], 500)
        self.assertAlmostEqual(c["_tp_line_price"], 11.0 * 0.98, places=4)

    def test_off_or_missing_volume_does_not_fire(self):
        p_off = dict(self.p, tp_profit_protect_enabled=False)
        c = base_ctx(last_price=10.70, tp_peak=11.0, volume_ratio=2.5)
        self.assertIsNone(lex.rule_take_profit(p_off, c))
        p = self._p(tp_profit_protect_enabled=False)
        c2 = base_ctx(last_price=10.70, tp_peak=11.0, volume_ratio=None)
        self.assertIsNone(lex.rule_take_profit(p, c2))

    def test_requires_min_profit_and_legacy_skips(self):
        p = self._p(tp_blowoff_min_profit_pct=8.0)
        c = base_ctx(last_price=10.70, tp_peak=11.0, volume_ratio=2.5)
        self.assertIsNone(lex._tp_blowoff_line(p, c, 11.0, 10.0, 7.0))
        p2 = self._p(legacy_position_codes=["600000"])
        # §LEGACY-POSITION-REMOVED（2026-12-29）：legacy 不再豁免 blowoff 线。
        self.assertAlmostEqual(
            lex._tp_blowoff_line(p2, c, 11.0, 10.0, 7.0), 10.78, places=4)

    def test_higher_of_protect_and_blowoff_wins(self):
        # 回吐阈值高到 5%：blowoff 线 10.78 高于 protect 线，命中 blowoff。
        p = self._p(tp_blowoff_retr_pct=2.0)
        c = base_ctx(last_price=10.70, tp_peak=11.0, volume_ratio=2.5)
        hit = lex.rule_take_profit(p, c)
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(c["_tp_line_price"], 10.78, places=4)


class B3ReduceVolTest(InstRulesBase):
    def _p(self, **over):
        p = dict(self.p, reduce_vol_enabled=True, reduce_vol_bars=3,
                 reduce_vol_mult=0.5, reduce_vol_floor_pp=0.0,
                 reduce_vol_cap_pp=10.0)
        p.update(over)
        return p

    def test_off_keeps_old_trim_line(self):
        c = base_ctx(last_price=9.79, bars_closed=bars())
        self.assertIsNone(lex.rule_reduce_position(self.p, c))

    def test_on_triggers_earlier_with_same_qty(self):
        p = self._p()
        c = base_ctx(last_price=9.79, bars_closed=bars())
        hit = lex.rule_reduce_position(p, c)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "reduce_position")
        self.assertAlmostEqual(c["_tp_line_price"], 9.8, places=4)
        # qty 仍是 reduce_position_fraction（0.5）整手向下取整
        base = base_ctx(last_price=9.2)
        old = lex.rule_reduce_position(self.p, base)
        self.assertEqual(hit["qty"], old["qty"])

    def test_cap_floor_and_ratio_never_above_cost(self):
        p = self._p(reduce_vol_cap_pp=1.0)
        c = base_ctx(last_price=9.72, bars_closed=bars())
        self.assertIsNone(lex.rule_reduce_position(p, c))
        c2 = base_ctx(last_price=9.69, bars_closed=bars())
        self.assertIsNotNone(lex.rule_reduce_position(p, c2))
        p_floor = self._p(reduce_vol_mult=0.1, reduce_vol_floor_pp=1.5)
        c3 = base_ctx(last_price=9.75, bars_closed=bars())
        self.assertAlmostEqual(
            lex._reduce_vol_ratio(p_floor, c3, 0.96), 0.975, places=4)
        p_huge = self._p(reduce_vol_mult=20.0, reduce_vol_cap_pp=50.0)
        c4 = base_ctx(last_price=10.0, bars_closed=bars())
        self.assertAlmostEqual(lex._reduce_vol_ratio(p_huge, c4, 0.96), 1.0)

    def test_missing_vol_or_legacy_falls_back(self):
        p = self._p()
        c = base_ctx(last_price=9.79)
        self.assertIsNone(lex.rule_reduce_position(p, c))
        p2 = dict(p, legacy_position_codes=["600000"])
        c2 = base_ctx(last_price=9.79, bars_closed=bars())
        # §LEGACY-POSITION-REMOVED（2026-12-29）：legacy 不再跳过缩量减仓线。
        self.assertIsNotNone(lex.rule_reduce_position(p2, c2))


if __name__ == "__main__":
    unittest.main()
