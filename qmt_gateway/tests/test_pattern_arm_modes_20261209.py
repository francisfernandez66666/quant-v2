# -*- coding: utf-8 -*-
"""W2 双凸武装态行为腿（门禁 §325 ② 的实现体）。

两态都跑**产物自己的** PARAMS：白名单不注入、rule_arm 不手工编。
被替换的只有规则函数（真身要 20 根日线，属 test_rules_ladder.py 的覆盖面）。

审计修正（PLAN §12 G2）：
  * _reset() 会清空 _PORTED_RULES / rule_arm，所以原件必须在 setUpClass 先存；
  * 买入有 2 轮/60s 确认窗，单轮 placed 恒空——三例都跑两轮，断言第二轮；
  * _Ctx 必须显式 import。
"""
import unittest

from test_carrier_replay_20261110 import (
    ReplayTest, _Counter, _Pos, _tick, _buy_signal, _Ctx, SYM, _T1, _T2)

KIND = "double_bump"


def _bump_hit():
    hit = dict(_buy_signal(short="DB600000"))
    hit["kind"] = KIND
    return hit


class DoubleBumpArmTest(unittest.TestCase):
    """只借 ReplayTest 的沙箱与 _reset，不继承它的基线用例。"""

    @classmethod
    def setUpClass(cls):
        ReplayTest.setUpClass.__func__(cls)
        # 烘出来的真值先存：_reset() 会把 rule_arm 清成 {}、_PORTED_RULES.clear()。
        cls._baked_arm = dict(cls.mod.PARAMS.get("rule_arm") or {})
        cls._baked_allow = list(cls.mod.PARAMS.get("enabled_strategies") or [])
        cls._baked_ported = dict(cls.mod._PORTED_RULES)

    def _reset(self, *args, **kwargs):
        return ReplayTest._reset(self, *args, **kwargs)

    def _prepare(self):
        self._reset(_Counter(positions=[_Pos(SYM, qty=0, cost=0.0,
                                             can_use=0, mv=0.0)]))
        mod = self.mod
        # 真白名单 / 真武装态复位（不是夹具，是产物原值）。
        mod.PARAMS["rule_arm"] = dict(self._baked_arm)
        mod.PARAMS["enabled_strategies"] = list(self._baked_allow)
        self.addCleanup(mod.PARAMS.__setitem__, "rule_arm", dict(self._baked_arm))
        self.addCleanup(mod.PARAMS.__setitem__, "enabled_strategies",
                        list(self._baked_allow))
        # ① 白名单真的是白名单（三连断言）。
        self.assertIn(KIND, mod.PARAMS["enabled_strategies"],
                      "产物白名单里没有 double_bump")
        self.assertGreaterEqual(len(mod.PARAMS["enabled_strategies"]), 40,
                                "白名单长度异常（疑似被换成夹具短名单）")
        self.assertIn("dragon", mod.PARAMS["enabled_strategies"],
                      "白名单疑似夹具")
        # ② 武装态是产物带的 live。
        self.assertEqual(mod.PARAMS["rule_arm"].get(KIND), "live",
                         "产物 rule_arm 里 double_bump 不是 live")
        # ③ 只替换规则函数本身，并把原件登记回去（从 _reset 前的快照取）。
        orig = self._baked_ported.get(KIND)
        self.assertIsNotNone(orig, "rules_ladder 没注册 double_bump")
        self.addCleanup(mod._PORTED_RULES.__setitem__, KIND, orig)
        mod._PORTED_RULES[KIND] = (lambda p, c: dict(_bump_hit()), "rules_ladder")
        # 内置买入腿不能同轮也发一单，否则 placed 撞车。
        mod.rule_pullback_buy = lambda p, c: None
        return mod

    def _run_two(self):
        self.clock.now = _T1.timestamp()
        s1 = self.mod.run_round(_Ctx({self.symbol: self.tick}), _T1)
        self.clock.now = _T2.timestamp()
        s2 = self.mod.run_round(_Ctx({self.symbol: self.tick}), _T2)
        return s2

    def test_double_bump_live_places(self):
        self._prepare()
        self._run_two()
        remarks = [str(order[9]) for order in self.placed]
        self.assertTrue(any("DB600000" in r for r in remarks),
                        "白名单在册 + arm=live 却不发单；remarks=%r" % (remarks,))

    def test_double_bump_switch_off_is_silent(self):
        mod = self._prepare()
        keep = [s for s in self._baked_allow if s != KIND]
        self.assertNotIn(KIND, keep)
        mod.PARAMS["enabled_strategies"] = keep
        summary = self._run_two()
        self.assertEqual(self.placed, [], "从白名单剔除后仍然发单了")
        reasons = [s.get("reason") for s in summary.get("skipped") or []]
        self.assertIn("rule_switch_off", reasons,
                      "剔除白名单后的拒绝原因应是 rule_switch_off，实为 %r" % (reasons,))

    def test_double_bump_shadow_still_silent(self):
        mod = self._prepare()
        arm = dict(self._baked_arm)
        arm[KIND] = "shadow"
        mod.PARAMS["rule_arm"] = arm
        summary = self._run_two()
        self.assertEqual(self.placed, [], "arm=shadow 却发单了")
        reasons = [s.get("reason") for s in summary.get("skipped") or []]
        self.assertIn("rule_shadow", reasons)


if __name__ == "__main__":
    unittest.main()
