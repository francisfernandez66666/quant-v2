# -*- coding: utf-8 -*-
"""双凸重开 live / 龙回头生产关闭态行为腿（2026-12-21 重开；门禁 §325 ② 的实现体）。

2026-12-16 §1.5 owner 裁决双凸与龙回头生产关闭；2026-12-21 owner 裁决重开
double_bump（云端白名单在册 + 盒子 rule_arm=live），dragon_return 仍生产关闭。
本文件锁四件事（全部跑**产物自己的** PARAMS：白名单不注入、rule_arm 不手工编）：
  * double_bump 在产物白名单内且 rule_arm == "live"；两轮确认后落 DB 备注；
  * dragon_return 不在白名单且 rule_arm == "off"；off 不发单、不记 shadow 命中；
  * shadow 态仍只观察不花钱（显式把 arm 临时改成 shadow 验证）；
  * 被移除/白名单外战法即使 arm=live 也被白名单硬上界拦成 switch_off（负锁）。
"""
import unittest

from test_carrier_replay_20261110 import (
    ReplayTest, _Counter, _Pos, _buy_signal, _Ctx, SYM, _T1, _T2)

SHORT = {"double_bump": "DB600000", "dragon_return": "DR600000"}


def _bump_hit(kind):
    hit = dict(_buy_signal(short=SHORT[kind]))
    hit["kind"] = kind
    return hit


class _ArmModesBase(unittest.TestCase):
    """只借 ReplayTest 的沙箱与 _reset，不继承它的基线用例。"""

    KIND = None
    WANT_MODE = None
    WANT_IN_WL = False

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
        if self.WANT_IN_WL:
            self.assertIn(self.KIND, mod.PARAMS["enabled_strategies"],
                          "产物白名单不含 " + self.KIND)
        else:
            self.assertNotIn(self.KIND, mod.PARAMS["enabled_strategies"],
                             "产物白名单仍含 %s（生产关闭未收口）" % self.KIND)
        self.assertGreaterEqual(len(mod.PARAMS["enabled_strategies"]), 40,
                                "白名单长度异常（疑似被换成夹具短名单）")
        self.assertIn("dragon", mod.PARAMS["enabled_strategies"],
                      "白名单疑似夹具")
        self.assertEqual(mod.PARAMS["rule_arm"].get(self.KIND), self.WANT_MODE,
                         "产物 rule_arm 里 %s 不是 %s" % (self.KIND, self.WANT_MODE))
        orig = self._baked_ported.get(self.KIND)
        self.assertIsNotNone(orig, "rules_ladder 没注册 " + self.KIND)
        self.addCleanup(mod._PORTED_RULES.__setitem__, self.KIND, orig)
        mod._PORTED_RULES[self.KIND] = (
            lambda p, c: dict(_bump_hit(self.KIND)), "rules_ladder")
        mod.rule_pullback_buy = lambda p, c: None
        mod._PORTED_RULES.pop("fac_replay_probe", None)
        return mod

    def _run_two(self):
        self.clock.now = _T1.timestamp()
        self.mod.run_round(_Ctx({self.symbol: self.tick}), _T1)
        self.clock.now = _T2.timestamp()
        return self.mod.run_round(_Ctx({self.symbol: self.tick}), _T2)


class DoubleBumpLiveTest(_ArmModesBase):
    KIND = "double_bump"
    WANT_MODE = "live"
    WANT_IN_WL = True

    def test_double_bump_live_places(self):
        self._prepare()
        self._run_two()
        remarks = [str(order[9]) for order in self.placed]
        self.assertTrue(any("DB600000" in r for r in remarks),
                        "白名单在册 + arm=live 却不发单；remarks=%r" % (remarks,))

    def test_double_bump_removed_from_whitelist_even_live_is_switch_off(self):
        mod = self._prepare()
        mod.PARAMS["enabled_strategies"] = [
            x for x in mod.PARAMS["enabled_strategies"] if x != self.KIND]
        summary = self._run_two()
        self.assertEqual(self.placed, [],
                         "白名单外 + arm=live 仍发单（绕过白名单）")
        reasons = [s.get("reason") for s in summary.get("skipped") or []]
        self.assertIn("rule_switch_off", reasons,
                      "白名单外的拒绝原因应是 rule_switch_off，实为 %r" % (reasons,))

    def test_double_bump_shadow_still_silent(self):
        mod = self._prepare()
        arm = dict(self._baked_arm)
        arm[self.KIND] = "shadow"
        mod.PARAMS["rule_arm"] = arm
        summary = self._run_two()
        self.assertEqual(self.placed, [], "arm=shadow 却发单了")
        reasons = [s.get("reason") for s in summary.get("skipped") or []]
        self.assertIn("rule_shadow", reasons,
                      "arm=shadow 的拒绝原因应是 rule_shadow，实为 %r" % (reasons,))
        self.assertTrue(self.mod._STATE.get("shadow_hits"),
                        "shadow 态应记影子命中")


class DragonReturnOffTest(_ArmModesBase):
    KIND = "dragon_return"
    WANT_MODE = "off"
    WANT_IN_WL = False

    def test_dragon_return_off_is_silent(self):
        self._prepare()
        summary = self._run_two()
        self.assertEqual(self.placed, [], "生产关闭（arm=off）却发单了")
        reasons = [s.get("reason") for s in summary.get("skipped") or []]
        self.assertIn("rule_off", reasons,
                      "arm=off 的拒绝原因应是 rule_off，实为 %r" % (reasons,))
        self.assertFalse(self.mod._STATE.get("shadow_hits"),
                         "arm=off 不得记影子命中")

    def test_dragon_return_out_of_whitelist_even_live_is_switch_off(self):
        mod = self._prepare()
        arm = dict(self._baked_arm)
        arm[self.KIND] = "live"
        mod.PARAMS["rule_arm"] = arm
        summary = self._run_two()
        self.assertEqual(self.placed, [],
                         "白名单外 + arm=live 仍发单（绕过白名单）")
        reasons = [s.get("reason") for s in summary.get("skipped") or []]
        self.assertIn("rule_switch_off", reasons,
                      "白名单外的拒绝原因应是 rule_switch_off，实为 %r" % (reasons,))

    def test_dragon_return_shadow_still_silent(self):
        mod = self._prepare()
        arm = dict(self._baked_arm)
        arm[self.KIND] = "shadow"
        mod.PARAMS["rule_arm"] = arm
        mod.PARAMS["enabled_strategies"] = list(self._baked_allow) + [self.KIND]
        summary = self._run_two()
        self.assertEqual(self.placed, [], "arm=shadow 却发单了")
        reasons = [s.get("reason") for s in summary.get("skipped") or []]
        self.assertIn("rule_shadow", reasons,
                      "arm=shadow 的拒绝原因应是 rule_shadow，实为 %r" % (reasons,))
        self.assertTrue(self.mod._STATE.get("shadow_hits"),
                        "shadow 态应记影子命中")


if __name__ == "__main__":
    unittest.main()
