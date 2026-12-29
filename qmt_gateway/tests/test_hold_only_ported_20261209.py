# -*- coding: utf-8 -*-
"""ITEM-9 2026-12-10（门禁 §328 ③ 改写）：盒子不再按 hold_only 拦卖。

历史形态（2026-12-09 HOLD-ONLY-PORTED）：内置四腿阶梯与移植卖腿两条循环各自
判 `tp_plan[day][code].hold_only`，命中就 skip。owner 2026-12-10 裁定（方案
docs/PLAN_CLOUD_BOX_UNIFY_20261210.md §10.2 ITEM-9）把这层镜像锁删掉——云端
`position_flags` 是唯一裁决点，盒子跟着一份可能已经过期的 tp_plan 再判一次，
结果是「云端清了 flag、盒子还拿旧计划拦着卖」这类静默停摆（000995 在 12-08
整场被锁仓跳过即此形态）。

本文件钉住改后的三件事：
  1) hold_only=True 时移植卖腿（break_down）两轮确认后**仍能卖出**——锁不再生效；
  2) skip 里**不再出现** reason=hold_only（否则说明某处镜像锁又长回来了）；
  3) T 腿那条腿仍读得到 hold_only（build_context 的 ctx 读数保留）——锁仓语义
     在 T 准入里仍然成立，删的只是"盒子自己拦卖"这一层。
"""
import unittest

from test_carrier_replay_20261110 import (
    ReplayTest, _Counter, _Pos, _tick, SYM, _T1, _T2, _Ctx)


class HoldOnlyNoBoxBlockTest(unittest.TestCase):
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
        # Clear the fixture's default injected buy to keep this sell-only scenario clean.
        mod._PORTED_RULES.pop("fac_replay_probe", None)
        return mod

    def test_locked_ported_sell_now_places(self):
        """ITEM-9：hold_only=True 不再拦移植卖腿，两轮确认后照常发单。"""
        mod = self._prepare(True)
        self.clock.now = _T1.timestamp()
        s1 = mod.run_round(self._ctx(), _T1)
        self.clock.now = _T2.timestamp()
        s2 = mod.run_round(self._ctx(), _T2)
        self.assertEqual(len(self.placed), 1,
                         "hold_only 已不拦卖，两轮确认后应发 1 单：skipped=%r"
                         % ((s1.get("skipped") or []) + (s2.get("skipped") or []),))

    def test_no_hold_only_skip_reason(self):
        """负锁：skip 里不许再出现 reason=hold_only（盒子拦卖那一层必须真的删掉）。"""
        mod = self._prepare(True)
        self.clock.now = _T1.timestamp()
        s1 = mod.run_round(self._ctx(), _T1)
        self.clock.now = _T2.timestamp()
        s2 = mod.run_round(self._ctx(), _T2)
        skips = (s1.get("skipped") or []) + (s2.get("skipped") or [])
        hits = [x for x in skips if x.get("reason") == "hold_only"]
        self.assertEqual(hits, [], "hold_only 镜像锁回潮了：%r" % (hits,))

    def test_t_readout_keeps_hold_only(self):
        """读数保留：T 腿的 ctx 仍写着 hold_only（只读留痕，不再作为执行判据）。

        T 腿的 ctx 是在 `_run_t` 内部逐票拼的（需要锚点簿、柜台单、宏观快照），
        单测里整轮复现成本很高；这里锁的是"读数行还在"这一件事——删掉它就是
        「盒子连留痕都没有了」，与 owner 要求的"读数可保留"不符。
        读的是仓库里的源文件（不是构建产物）：产物把 `rules_t` 等模块内联进来了，
        而 T 准入本身仍合法地读 `hold_only`（`t_chase_back` 那条，ITEM-9 不动它）。
        """
        import os
        here = os.path.dirname(os.path.abspath(__file__))
        src = open(os.path.join(here, "..", "qmt_internal_strategy.py"),
                   encoding="utf-8").read()
        self.assertIn('"hold_only": bool((plan_now or {}).get("hold_only"))', src,
                      "T 腿 ctx 的 hold_only 读数被删了（留痕要求保留）")
        # 负锁：战略/战法卖腿里只剩这一处消费（dict 键），不许再长出第二条执行判据。
        code_lines = [ln for ln in src.splitlines()
                      if "hold_only" in ln and not ln.strip().startswith("#")]
        self.assertEqual(len(code_lines), 1,
                         "hold_only 又被当判据读了：%r" % (code_lines,))

    def _ctx(self):
        return _Ctx({self.symbol: self.tick})


if __name__ == "__main__":
    unittest.main()
