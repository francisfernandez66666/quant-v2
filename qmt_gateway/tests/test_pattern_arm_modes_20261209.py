# -*- coding: utf-8 -*-
"""双凸生产关闭态行为腿（2026-12-16 §1.5；门禁 §325 ② 的实现体）。

§1.5 owner 裁决：double_bump / dragon_return 生产关闭（云端白名单移除 + 盒子 rule_arm=off）。
本文件锁三件事（全部跑**产物自己的** PARAMS：白名单不注入、rule_arm 不手工编）：
  * 白名单里不含 double_bump（云端/盒子同源）；
  * 产物 rule_arm.double_bump == "off"；off 不发单、不记 shadow 命中；
  * shadow 态仍只观察不花钱（显式把 arm 临时改成 shadow 验证）；
  * 被移除战法即使 arm=live 也被白名单硬上界拦成 switch_off（负锁）。
"""
import unittest

from test_carrier_replay_20261110 import (
    ReplayTest, _Counter, _Pos, _buy_signal, _Ctx, SYM, _T1, _T2)

KIND = "double_bump"


def _bump_hit(kind=KIND):
    hit = dict(_buy_signal(short="DB600000"))
    hit["kind"] = kind
    return hit


class DoubleBumpArmTest(unittest.TestCase):
    """只借 ReplayTest 的沙箱与 _reset，不继承它的基线用例。"""

    KINDS = KIND

    @classmethod
    def setUpClass(cls):
        ReplayTest.setUpClass.__func__(cls)
        cls._baked_arm = dict(cls.mod.PARAMS.get("rule_arm") or {})
        cls._baked_allow = list(cls.mod.PARAMS.get("enabled_strategies") or [])
        cls._baked_ported = dict(cls.mod._PORTED_RULES)

    def _reset(self, *args, **kwargs):
        return ReplayTest._reset(self, *args, **kwargs)

    def _prepare(self):
        self._reset(_Counter(positions=[_Pos(SYM, qty=0, cost=0.0,
                                             can_use=0, mv=0.0)]))
        mod = self.mod
        mod.PARAMS["rule_arm"] = dict(self._baked_arm)
        mod.PARAMS["enabled_strategies"] = list(self._baked_allow)
        self.addCleanup(mod.PARAMS.__setitem__, "rule_arm", dict(self._baked_arm))
        self.addCleanup(mod.PARAMS.__setitem__, "enabled_strategies",
                        list(self._baked_allow))
        self.assertNotIn(self.KINDS, mod.PARAMS["enabled_strategies"],
                         "产物白名单仍含 double_bump（§1.5 生产关闭未收口）")
        self.assertGreaterEqual(len(mod.PARAMS["enabled_strategies"]), 40,
                                "白名单长度异常（疑似被换成夹具短名单）")
        self.assertIn("dragon", mod.PARAMS["enabled_strategies"],
                      "白名单疑似夹具")
        self.assertEqual(mod.PARAMS["rule_arm"].get(self.KINDS), "off",
                         "产物 rule_arm 里 double_bump 不是 off")
        orig = self._baked_ported.get(self.KINDS)
        self.assertIsNotNone(orig, "rules_ladder 没注册 double_bump")
        self.addCleanup(mod._PORTED_RULES.__setitem__, self.KINDS, orig)
        mod._PORTED_RULES[self.KINDS] = (lambda p, c: dict(_bump_hit(self.KINDS)), "rules_ladder")
        mod.rule_pullback_buy = lambda p, c: None
        return mod

    def _run_two(self):
        self.clock.now = _T1.timestamp()
        self.mod.run_round(_Ctx({self.symbol: self.tick}), _T1)
        self.clock.now = _T2.timestamp()
        return self.mod.run_round(_Ctx({self.symbol: self.tick}), _T2)

    def test_double_bump_off_is_silent(self):
        self._prepare()
        summary = self._run_two()
        self.assertEqual(self.placed, [], "生产关闭（arm=off）却发单了")
        reasons = [s.get("reason") for s in summary.get("skipped") or []]
        self.assertIn("rule_off", reasons,
                      "arm=off 的拒绝原因应是 rule_off，实为 %r" % (reasons,))
        self.assertFalse(self.mod._STATE.get("shadow_hits"),
                         "arm=off 不得记影子命中")

    def test_double_bump_out_of_whitelist_even_live_is_switch_off(self):
        """被移除战法即使 arm=live 也被白名单硬上界拦成 switch_off（负锁）。"""
        mod = self._prepare()
        arm = dict(self._baked_arm)
        arm[self.KINDS] = "live"
        mod.PARAMS["rule_arm"] = arm
        summary = self._run_two()
        self.assertEqual(self.placed, [], "白名单外 + arm=live 仍发单（绕过白名单）")
        reasons = [s.get("reason") for s in summary.get("skipped") or []]
        self.assertIn("rule_switch_off", reasons,
                      "白名单外的拒绝原因应是 rule_switch_off，实为 %r" % (reasons,))

    def test_double_bump_shadow_still_silent(self):
        mod = self._prepare()
        arm = dict(self._baked_arm)
        arm[self.KINDS] = "shadow"
        mod.PARAMS["rule_arm"] = arm
        mod.PARAMS["enabled_strategies"] = list(self._baked_allow) + [self.KINDS]
        summary = self._run_two()
        self.assertEqual(self.placed, [], "arm=shadow 却发单了")
        reasons = [s.get("reason") for s in summary.get("skipped") or []]
        self.assertIn("rule_shadow", reasons,
                      "arm=shadow 的拒绝原因应是 rule_shadow，实为 %r" % (reasons,))
        self.assertTrue(self.mod._STATE.get("shadow_hits"),
                        "shadow 态应记影子命中")


class DragonReturnArmTest(DoubleBumpArmTest):
    """龙回头与双凸对称：同样受生产关闭/白名单硬上界锁。"""

    KINDS = "dragon_return"


if __name__ == "__main__":
    unittest.main()
