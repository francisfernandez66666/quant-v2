# -*- coding: utf-8 -*-
"""HOLD-ONLY-PORTED 2026-12-09（门禁 §328 ③）：移植卖腿必须认 hold_only。

锁仓（position_flags.hold_only → tp_plan[day][code].hold_only）过去只拦内置
四腿阶梯，break_down 等移植卖腿走另一条循环、能绕过锁仓把票卖掉。本用例
用回放夹具跑真实 run_round，钉住两件事：
  1) hold_only=True 时移植卖腿被挡在确认窗之前，placed 为空且 skip 点名
     reason=hold_only / code=600000.SH；
  2) 同一夹具改成 hold_only=False 后，两轮确认通过后真能卖出——
     证明挡住它的是锁仓，而不是夹具本身发不出单。
"""
import unittest

from test_carrier_replay_20261110 import (
    ReplayTest, _Counter, _Pos, _tick, SYM, _T1, _T2)


class HoldOnlyPortedTest(unittest.TestCase):
    """只借用 ReplayTest 的沙箱构建与 _reset，不继承它的基线用例。"""

    @classmethod
    def setUpClass(cls):
        ReplayTest.setUpClass.__func__(cls)

    def _reset(self, *args, **kwargs):
        # ReplayTest._reset 是实例方法，这里显式借用（self 仍是本类实例）。
        return ReplayTest._reset(self, *args, **kwargs)

    def _prepare(self, hold_only):
        # 顺序铁律（PLAN §12 G4）：_reset() 会清空 _PORTED_RULES / rule_arm，
        # 所以规则、武装态必须在 _reset() 之后写。
        self._reset(_Counter(
            positions=[_Pos(SYM, qty=1000, cost=10.0, can_use=1000, mv=10000.0)]))
        mod = self.mod
        mod.PARAMS["tp_plan"] = {"20261110": {"600000": {"hold_only": hold_only}}}
        mod.PARAMS["rule_arm"] = {"break_down": "live"}
        mod._PORTED_RULES["break_down"] = (
            lambda params, ctx: {"kind": "break_down", "side": "sell",
                                 "short_code": "BD600000", "qty": 1000,
                                 "price": 10.5, "amount": 10500.0,
                                 "symbol": SYM},
            "rules_form")
        # 清掉夹具默认注入的买入信号，否则同轮多一笔买单干扰断言。
        mod.rule_pullback_buy = lambda params, ctx: None
        return mod

    def test_locked_ported_sell_is_blocked(self):
        mod = self._prepare(True)
        self.clock.now = _T1.timestamp()
        s1 = mod.run_round(self._ctx(), _T1)
        self.clock.now = _T2.timestamp()
        s2 = mod.run_round(self._ctx(), _T2)
        self.assertEqual(self.placed, [], "锁仓下移植卖腿仍发单了")
        skips = (s1.get("skipped") or []) + (s2.get("skipped") or [])
        hits = [x for x in skips if x.get("reason") == "hold_only"]
        self.assertTrue(hits, "skip 里没有 hold_only：%r" % (skips,))
        self.assertTrue(any(x.get("code") == SYM for x in hits),
                        "hold_only skip 没带 code：%r" % (hits,))

    def test_unlocked_ported_sell_places_after_confirm(self):
        mod = self._prepare(False)
        self.clock.now = _T1.timestamp()
        mod.run_round(self._ctx(), _T1)
        self.clock.now = _T2.timestamp()
        s2 = mod.run_round(self._ctx(), _T2)
        self.assertEqual(len(self.placed), 1,
                         "解锁后两轮确认仍发不出单：skipped=%r" % (s2.get("skipped"),))

    def _ctx(self):
        from test_carrier_replay_20261110 import _Ctx
        return _Ctx({self.symbol: self.tick})


if __name__ == "__main__":
    unittest.main()
