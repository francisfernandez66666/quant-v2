# test_zero_gates_round_20261210.py — §CLOUD-BOX-UNIFY ITEM-3/5/6/7 的「0=关」整轮行为腿。
#
# P1 批次有四条同形陷阱：把参数写成 0 却留着旧判据 ⇒ 全天零买入 / 全天拒新开。
# `test_order_amount_cap_zero_20261211.py` 已经锁住 ITEM-4（单笔帽）与 ITEM-6 的
# 规则层腿（`rule_daily_buy_cap_ok` / `rule_remaining_quota` / `rules_factor`），
# 但**整轮**（`run_round`）这一层还缺三条：`max_positions`、`day_loss_limit_pct`、
# `min_cash_after_reserve_pct` —— 这三条只在 `run_round` 的上下文里成立，规则层
# 单测看不见它们。本文件补的正是这三条，每条都配一条反向锁（正数档必须仍拦），
# 否则「0 放行」的用例在参数回潮成 6/3.5/0.2 时也照样绿。
#
# English: full-round behaviour legs for the three 0-means-off knobs that only exist
# inside `run_round` (max positions / day-loss fuse / residual cash floor), each with a
# negative lock so a rolled-back parameter value cannot pass this file.
import unittest

# 只 import 模块、不把 ReplayTest 绑成模块级名字：一旦绑上，pytest 会把它的 12 条基线
# 用例也收进本文件（红绿读数会被混进无关失败）。夹具按 `_replay.X` 显式取。
import test_carrier_replay_20261110 as _replay

OTHER = "600519.SH"


class _RoundCase(unittest.TestCase):
    """只借用 ReplayTest 的沙箱与 _reset，不继承它的基线用例。"""

    @classmethod
    def setUpClass(cls):
        _replay.ReplayTest.setUpClass.__func__(cls)

    def _reset(self, *args, **kwargs):
        return _replay.ReplayTest._reset(self, *args, **kwargs)

    def _ctx(self):
        ticks = {self.symbol: self.tick}
        if OTHER != self.symbol:
            ticks[OTHER] = _replay._tick(price=100.0)
        return _replay._Ctx(ticks)

    def _run_two_rounds(self):
        """买入需要「持续命中」：两次相隔 180s（>= buy_confirm_min_span_sec）的轮次。"""
        self.clock.now = _replay._T1.timestamp()
        s1 = self.mod.run_round(self._ctx(), _replay._T1)
        self.clock.now = _replay._T2.timestamp()
        s2 = self.mod.run_round(self._ctx(), _replay._T2)
        return (s1.get("skipped") or []) + (s2.get("skipped") or [])


class MaxPositionsZeroTest(_RoundCase):
    """ITEM-3 盒子侧：`max_positions=0` 必须「不限只数」，而不是「一只都不许开」。"""

    def _prepare(self, max_positions):
        # 账本里先有一只**别的票**（信号票本身没持仓 ⇒ 意图是 new，才会过持仓数闸）。
        self._reset(_replay._Counter(positions=[_replay._Pos(OTHER, qty=1000, cost=100.0, can_use=1000, mv=100000.0)],
                             cash=500000.0, total=500000.0))
        self.mod.PARAMS["max_positions"] = max_positions
        self.mod.PARAMS["order_amount_cap"] = 0.0
        return self.mod

    def test_zero_does_not_refuse_new_buy(self):
        """0=不限：已持 1 只时新票照常下单（第 1 只就撞墙才是"0=全拒"的形态）。"""
        self._prepare(0)
        skips = self._run_two_rounds()
        reasons = [s.get("reason") for s in skips]
        self.assertNotIn("max_positions", reasons,
                         "max_positions=0 不许拒新买：skips=%r" % (skips,))
        self.assertEqual(len(self.placed), 1,
                         "max_positions=0 时两轮确认后应发 1 单：skips=%r" % (skips,))

    def test_positive_still_refuses(self):
        """反向锁：上限 1、已持 1 只 ⇒ 新票必须被这道闸拦住（负锁不能恒绿）。"""
        self._prepare(1)
        skips = self._run_two_rounds()
        reasons = [s.get("reason") for s in skips]
        self.assertIn("max_positions", reasons,
                      "max_positions=1 且已持 1 只时必须拦住：skips=%r" % (skips,))
        self.assertEqual(len(self.placed), 0)


class DayLossZeroTest(_RoundCase):
    """ITEM-7 盒子侧：`day_loss_limit_pct=0` 是「关闸」，不是「最严档」。

    判据历史形态是 `(-day_loss) >= total*pct/100`：pct=0 ⇒ 当日只要有**任何**已实现亏损
    就恒真 ⇒ 全天禁买。所以这条行为腿的红/绿直接区分「改值 + 改判据」与「只改值」。
    已实现亏损的**解析**层（DEAL 字段族、成本冻结）另有 test_carrier_gates_20261110 的四条腿；
    这里桩掉 `_day_loss_pct` 的返回值，只考闸门本身（与 tick 桩同一手法）。
    """

    def _prepare(self, pct, day_loss):
        self._reset(_replay._Counter(positions=[], cash=500000.0, total=500000.0))
        self.mod.PARAMS["day_loss_limit_pct"] = pct
        self.mod._day_loss_pct = lambda deals, positions, day: (day_loss, True)
        return self.mod

    def test_zero_lets_the_buy_through_with_realized_loss(self):
        """0=关：当日已实现亏损 5000 元，仍然放行买入。"""
        self._prepare(0, -5000.0)
        skips = self._run_two_rounds()
        reasons = [s.get("reason") for s in skips]
        self.assertEqual([r for r in reasons if r and "day_loss" in r], [],
                         "day_loss_limit_pct=0 不许熔断：skips=%r" % (skips,))
        self.assertEqual(len(self.placed), 1, "0=关时两轮确认后应发 1 单：skips=%r" % (skips,))

    def test_negative_is_treated_as_off(self):
        """负值同义为关（防脏参数把闸变成恒真）。"""
        self._prepare(-1.0, -5000.0)
        skips = self._run_two_rounds()
        self.assertEqual(len(self.placed), 1, "负值应视为关：skips=%r" % (skips,))

    def test_positive_pct_still_blocks(self):
        """反向锁：3.5% × 总资产 50 万 = 17500，亏 20000 ⇒ 必须停买。"""
        self._prepare(3.5, -20000.0)
        skips = self._run_two_rounds()
        reasons = [s.get("reason") for s in skips]
        self.assertEqual(len(self.placed), 0, "超阈值必须停买：skips=%r" % (skips,))
        self.assertTrue(any(r and "day_loss" in r for r in reasons),
                        "停买原因要点名 day_loss（读面必须说得出为什么）：skips=%r" % (skips,))


class ReservePctZeroTest(_RoundCase):
    """ITEM-5 盒子侧：`min_cash_after_reserve_pct=0` ⇒ 不再按总资产比例留现金。

    形态：总资产 10 万、可用现金 2.5 万、建仓底线 1 万。
      * 比例 0.2 ⇒ 预留 2 万 ⇒ 可用 5 千 < 底线 ⇒ 本单买不了；
      * 比例 0   ⇒ 可用 2.5 万 ⇒ 正常下单。
    两者之差就是「总资产 20% 永远不参与买入」这条缓冲。
    """

    def _prepare(self, pct):
        self._reset(_replay._Counter(positions=[], cash=25000.0, total=100000.0))
        self.mod.PARAMS["min_cash_after_reserve_pct"] = pct
        self.mod.PARAMS["min_cash_reserve"] = 0.0
        self.mod.PARAMS["min_order_amount"] = 10000.0
        self.mod.PARAMS["order_amount_cap"] = 0.0
        return self.mod

    def test_zero_pct_uses_the_whole_cash(self):
        self._prepare(0.0)
        skips = self._run_two_rounds()
        self.assertEqual(len(self.placed), 1,
                         "reserve=0 时 2.5 万现金应够下单：skips=%r" % (skips,))

    def test_positive_pct_still_reserves(self):
        """反向锁：20% 预留把可用现金压到 5 千 ⇒ 买不了（负锁不能恒绿）。"""
        self._prepare(0.2)
        self._run_two_rounds()
        self.assertEqual(len(self.placed), 0,
                         "reserve=20%% 时应买不了（可用 5 千 < 底线 1 万）")
