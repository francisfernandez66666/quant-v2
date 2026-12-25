# test_sell_ladder_pending_20261222.py — §P3 卖腿阶梯 pending 不阻塞低优先级确认腿（2026-12-22）。
#
# 现场（000521）：stop_loss 命中后 5 分钟确认窗内无条件 break，
# 导致已满足自身窗口的 reduce 根本不被评估，跌破 -4% 后分批止损被挡。
# 本文件用桩 rule_* + 真实 _confirm_sell 钉四腿全评估、确认腿按风险序取首、
# 未命中腿仍由 _run_round_after_signals 清时钟、line_now 语义。
import importlib.util
import os
import sys
import unittest

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, GW_DIR)
_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_sell_ladder", os.path.join(GW_DIR, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)

DAY = "20261222"
SYM = "000521.SZ"
BASE = 1766377000.0  # 2026-12-22 10:16:40 +08:00 量级（仅作单调时钟）


class SellLadderPendingTest(unittest.TestCase):
    def setUp(self):
        self.saved_state = dict(mod._STATE)
        self.saved_params = dict(mod.PARAMS)
        mod._STATE.clear()
        mod._STATE.update({
            "sell_obs": {}, "sell_obs_day": "", "warned": {},
            "sell_obs_restore_day": "", "sell_lines": {}, "basis": {},
            "basis_day": "",
        })
        mod.PARAMS.clear()
        mod.PARAMS.update({
            "sell_confirm_window_min": 15,
            "sell_confirm_window_min_stop_loss": 5,
            "sell_confirm_window_min_take_profit_clear": 15,
            "sell_confirm_window_cap_min": 30,
            "sell_confirm_rebound_pct": 0,
        })
        self.hit = {"stop_loss": False, "reduce": False,
                    "take_profit_clear": False, "take_profit": False}
        self.lines = {"stop_loss": None, "reduce": None,
                      "take_profit_clear": None, "take_profit": None}
        self.saved_attrs = {}
        self._stub("rule_stop_loss", self._mk_rule("stop_loss"))
        self._stub("rule_reduce_position", self._mk_rule("reduce"))
        self._stub("rule_take_profit_clear", self._mk_rule("take_profit_clear"))
        self._stub("rule_take_profit", self._mk_rule("take_profit"))
        self._stub("_state_live_add", lambda *a, **kw: None)
        self._stub("_tp_plan_of", lambda day, sym: {})
        self.live_calls = []

    def tearDown(self):
        for name, value in self.saved_attrs.items():
            if value is _MISSING:
                delattr(mod, name)
            else:
                setattr(mod, name, value)
        mod._STATE.clear()
        mod._STATE.update(self.saved_state)
        mod.PARAMS.clear()
        mod.PARAMS.update(self.saved_params)

    def _stub(self, name, fn):
        if name not in self.saved_attrs:
            self.saved_attrs[name] = getattr(mod, name, _MISSING)
        setattr(mod, name, fn)

    def _mk_rule(self, kind):
        def _rule(_params, ctx):
            ctx.pop("_tp_gate_reason", None)
            ctx.pop("_stop_guard_reason", None)
            ctx.pop("_tp_line_price", None)
            if self.lines.get(kind) is not None:
                ctx["_tp_line_price"] = self.lines[kind]
            if not self.hit.get(kind):
                return None
            return {"short_code": kind, "side": "sell", "kind": kind}
        return _rule

    def _ctx(self):
        return {"last_price": 4.9}

    def _summary(self):
        return {"skipped": [], "below_cost": []}

    def _ladder(self, now, bull=None):
        return mod._run_round_sell_ladder(
            SYM, self._ctx(), DAY, now, 4.9, self._summary(), bull)

    def _obs(self, kind):
        return mod._STATE["sell_obs"][(DAY, SYM, kind)]

    def _run_round_after_signals(self, seen_kinds):
        cleared = []
        orig_clear = mod._sell_obs_clear

        def _clear(day, sym, kind, last=None):
            cleared.append(kind)
        mod._sell_obs_clear = _clear
        try:
            mod._run_round_after_signals(SYM, self._ctx(), DAY, 4.9,
                                         seen_kinds, self._summary())
        finally:
            mod._sell_obs_clear = orig_clear
        return cleared

    def test_stop_loss_pending_does_not_block_confirmed_reduce(self):
        # reduce 先命中自我计时；stop_loss 后命中尚在 5 分钟窗内，
        # 同轮 reduce 满 15 分钟确认 ⇒ 输出 reduce，且已命中腿不被清钟。
        self.hit["reduce"] = True
        self.lines["reduce"] = 4.95
        self._ladder(BASE)
        self.hit["stop_loss"] = True
        self.lines["stop_loss"] = 5.05
        self._ladder(BASE + 880.0)  # stop_loss 起钟（pending）
        signals, sell_hit, seen, _bull, _line = self._ladder(BASE + 900.0)
        self.assertEqual(len(signals), 1)
        self.assertEqual(signals[0][0]["short_code"], "reduce")
        self.assertTrue(sell_hit)
        self.assertIn("stop_loss", seen)
        self.assertIn("reduce", seen)
        cleared = self._run_round_after_signals(seen) or []
        self.assertNotIn("stop_loss", cleared)
        self.assertNotIn("reduce", cleared)

    def _seed_reduce_then_stop_same_round(self, now=BASE + 900.0):
        # 第一轮（BASE）只有 reduce 命中（pending，起钟）。
        self.hit["reduce"] = True
        self.lines["reduce"] = 4.95
        self._ladder(BASE)
        # 第二轮（BASE+900=reduce 15 分钟窗满）stop_loss 首次命中（pending），
        # reduce 已满足自身窗口必须被输出为 reduce。
        self.hit["stop_loss"] = True
        self.lines["stop_loss"] = 5.05
        return now

    def test_confirmed_reduce_wins_while_stop_loss_pending(self):
        now = self._seed_reduce_then_stop_same_round()
        signals, _sell_hit, seen, bull, _line = self._ladder(now, {"side": "buy"})
        self.assertEqual(len(signals), 1)
        self.assertEqual(signals[0][0]["short_code"], "reduce")
        self.assertIn("stop_loss", seen)
        self.assertIn("reduce", seen)
        self.assertIsNone(bull, "有 pending 腿时不得把 bull 传回买入链")
        stop_entry = self._obs("stop_loss")
        self.assertEqual(stop_entry["first_hit_at"], now)
        self.assertEqual(stop_entry["since"], now)
        # 再走一轮（+60s）：stop_loss 仍 pending，其锚点不得漂移；仍输出 reduce。
        signals2, _sell_hit, _seen, _bull, _line = self._ladder(now + 60.0)
        self.assertEqual(signals2[0][0]["short_code"], "reduce")
        stop_after = self._obs("stop_loss")
        self.assertEqual(stop_after["first_hit_at"], now)
        self.assertEqual(stop_after["since"], now)

    def test_confirmed_stop_loss_precedes_confirmed_reduce(self):
        self.hit["stop_loss"] = True
        self.lines["stop_loss"] = 5.05
        self.hit["reduce"] = True
        self.lines["reduce"] = 4.95
        # stop_loss 5 分钟窗先满（300s），reduce 15 分钟满（900s）后两者都确认。
        self._ladder(BASE)
        signals, _sell_hit, _seen, _bull, _line = self._ladder(BASE + 300.0)
        self.assertEqual(len(signals), 1)
        self.assertEqual(signals[0][0]["short_code"], "stop_loss")
        signals2, _sell_hit, _seen, _bull, _line = self._ladder(BASE + 900.0)
        self.assertEqual(len(signals2), 1)
        self.assertEqual(signals2[0][0]["short_code"], "stop_loss",
                         "确认腿必须按风险序取第一条（stop_loss > reduce）")
        # 同一轮最多一条 signals
        self.assertEqual(len(signals2), 1)

    # 两条腿同时命中时都留痕并推进观察钟，且每轮最多一条 signals。
    def test_both_pending_leave_traces_and_advance_clocks(self):
        self.hit["stop_loss"] = True
        self.hit["reduce"] = True
        signals, sell_hit, seen, bull, _line = self._ladder(BASE, {"side": "buy"})
        self.assertEqual(signals, [])
        self.assertTrue(sell_hit)
        self.assertEqual(seen, {"stop_loss", "reduce"})
        self.assertIsNone(bull)
        for kind in ("stop_loss", "reduce"):
            entry = self._obs(kind)
            self.assertEqual(entry["rounds"], 1)
            self.assertEqual(entry["first_hit_at"], BASE)
            self.assertEqual(entry["why"], "pending")
        summary2 = self._summary()
        signals2, _sell_hit, seen2, _bull, _line = mod._run_round_sell_ladder(
            SYM, self._ctx(), DAY, BASE + 30.0, 4.9, summary2, None)
        self.assertEqual(signals2, [])
        self.assertEqual(seen2, {"stop_loss", "reduce"})
        reasons = [row.get("reason") for row in summary2["skipped"]]
        self.assertEqual(reasons.count("sell_confirm_pending"), 2)
        for kind in ("stop_loss", "reduce"):
            entry = self._obs(kind)
            self.assertEqual(entry["rounds"], 2)
            self.assertEqual(entry["first_hit_at"], BASE)

    def test_unhit_reduce_clock_is_cleared_after_ladder(self):
        # Rollback tier: explicit monotonic off keeps the legacy clear call path.
        mod.PARAMS["sell_confirm_monotonic_enabled"] = False
        self.hit["stop_loss"] = True
        signals, _sell_hit, seen, _bull, _line = self._ladder(BASE)
        self.assertEqual(signals, [])
        self.assertNotIn("reduce", seen)
        cleared = self._run_round_after_signals(seen)
        self.assertIn("reduce", cleared)
        self.assertIn("take_profit_clear", cleared)
        self.assertNotIn("stop_loss", cleared)
        # Monotonic tier: an unseen risk leg keeps its clock (no pop).
        mod.PARAMS["sell_confirm_monotonic_enabled"] = True
        mod._STATE["sell_obs"] = {}
        mod._STATE["sell_obs_day"] = DAY
        self.hit["stop_loss"] = False
        self.hit["reduce"] = True
        self.lines["reduce"] = 4.95
        self._ladder(BASE)
        self.assertIn((DAY, SYM, "reduce"), mod._STATE["sell_obs"])
        mod._sell_obs_clear(DAY, SYM, "reduce", 4.9)
        self.assertIn((DAY, SYM, "reduce"), mod._STATE["sell_obs"])
        # Non-risk legs still clear by the old buffer/absent path.
        mod._sell_obs_clear(DAY, SYM, "take_profit_clear", 4.9)
        self.assertNotIn((DAY, SYM, "take_profit_clear"), mod._STATE["sell_obs"])

    def test_line_now_semantics(self):
        # 1) 确认腿优先（风险序）：stop_loss 与 reduce 同轮确认取 stop_loss 线。
        self.hit["stop_loss"] = True
        self.hit["reduce"] = True
        self.lines["stop_loss"] = 5.05
        self.lines["reduce"] = 4.95
        self._ladder(BASE)
        _s, _h, _seen, _bull, line = self._ladder(BASE + 300.0)
        self.assertEqual(line, 5.05)
        # 2) 无确认取首命中腿：两者都 pending 时取风险序最前的 stop_loss 线。
        mod._STATE["sell_obs"] = {}
        line_pending = None
        _s, _h, _seen, _bull, line_pending = self._ladder(BASE + 1000.0)
        self.assertEqual(line_pending, 5.05)
        # 3) 全部未命中：兼容 last_line（最后评估时 ctx 收紧的线）。
        self.hit = {k: False for k in self.hit}
        self.lines = {"stop_loss": None, "reduce": None,
                      "take_profit_clear": None, "take_profit": None}
        _s, _h, _seen, _bull, line_none = self._ladder(BASE + 1060.0)
        self.assertIsNone(line_none)

    def test_000521_replay_reduce_confirms_while_stop_loss_pending(self):
        # 10:11:56 reduce 命中开始 15 分钟窗；10:26:56 stop_loss 命中（5 分钟 pending）
        # 同轮 reduce 满 15 分钟确认 ⇒ 输出 reduce，卖出调用只一次。
        sell_calls = []
        orig_confirm = mod._confirm_sell

        def _spy(day, symbol, kind, now, last, rebound=True):
            sell_calls.append((kind, now))
            return orig_confirm(day, symbol, kind, now, last, rebound=rebound)
        mod._confirm_sell = _spy
        try:
            now = self._seed_reduce_then_stop_same_round()
            signals, _h, seen, _bull, _line = self._ladder(now)
        finally:
            mod._confirm_sell = orig_confirm
        self.assertEqual(signals[0][0]["short_code"], "reduce")
        # 四腿都评估：stop_loss 与 reduce 各至少调用一次；take_profit* 无命中不调用确认。
        self.assertTrue(any(k == "stop_loss" for k, _t in sell_calls))
        self.assertTrue(any(k == "reduce" for k, _t in sell_calls))
        self.assertEqual(seen, {"stop_loss", "reduce"})
        # _confirm_sell 六参形态不变（rebound 默认 True）
        import inspect
        sig = inspect.signature(mod._confirm_sell)
        self.assertEqual(list(sig.parameters),
                         ["day", "symbol", "kind", "now", "last", "rebound"])


_MISSING = object()

if __name__ == "__main__":
    unittest.main()
