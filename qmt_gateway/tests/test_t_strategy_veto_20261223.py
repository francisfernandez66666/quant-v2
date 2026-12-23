# test_t_strategy_veto_20261223.py -- §399 因子反向裁决取消/禁止反向 T 腿行为锁
# (2026-12-23)。
#
# 覆盖：
#   1. _strategy_veto_hit 开关与方向对称（sell_first 看买入裁决，buy_first 看卖出裁决）；
#   2. t_signal_gate：dev<0 被 active_sell_verdict 拦（sell_veto），
#      dev>=0 被 active_buy_verdict 拦（buy_veto）；
#   3. 既有 candidate B / sell_veto / 止损线 guard 语义不变；
#   4. 在途 T 首腿遇反向裁决：ACTION_CANCEL + detail={"order": row}；
#   5. 开关 false 回滚旧行为；
#   6. t_accel_reason 两向 verdict 且 buy_first 不被买入裁决加速；
#   7. active_buy_verdict 用 live["buy_syms"]，不用 _round_signal_of（sent 后为空）；
#   8. cancel_leg 对 T 短码仍豁免（§SIGNAL-WATCH 不变量零回归）。
import copy
import importlib.util
import os
import sys
import unittest
from datetime import datetime

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
sys.path.insert(0, GATEWAY)

import rules_t as rt  # noqa: E402

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_t_veto_20261223", os.path.join(GATEWAY, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)


def _load_rules_tests():
    """复用 test_rules_t.py 的夹具（params/ctx/round_record/order_row）。"""
    path = os.path.join(HERE, "test_rules_t.py")
    spec = importlib.util.spec_from_file_location("t_veto_helpers_20261223", path)
    helper = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(helper)
    return helper


trt = _load_rules_tests()
NOW_TS = trt.NOW_TS
DAY = trt.DAY


class GateAndAccelTest(unittest.TestCase):
    """纯规则层：反向裁决开腿否决 + 在途加速/撤单。"""

    def test_strategy_veto_hit_switch_and_direction(self):
        # 开关关：无论裁决在不在场均不命中。
        for direction in (rt.T_DIR_SELL_FIRST, rt.T_DIR_BUY_FIRST):
            c = trt.ctx(active_buy_verdict=True, active_sell_verdict=True)
            self.assertFalse(rt._strategy_veto_hit(
                trt.params(t_strategy_veto_enabled=False), c, direction))
        # 开关开：只认反方向裁决。
        p = trt.params(t_strategy_veto_enabled=True)
        self.assertTrue(rt._strategy_veto_hit(
            p, trt.ctx(active_buy_verdict=True, active_sell_verdict=False),
            rt.T_DIR_SELL_FIRST))
        self.assertFalse(rt._strategy_veto_hit(
            p, trt.ctx(active_buy_verdict=False, active_sell_verdict=True),
            rt.T_DIR_SELL_FIRST))
        self.assertTrue(rt._strategy_veto_hit(
            p, trt.ctx(active_buy_verdict=False, active_sell_verdict=True),
            rt.T_DIR_BUY_FIRST))
        self.assertFalse(rt._strategy_veto_hit(
            p, trt.ctx(active_buy_verdict=True, active_sell_verdict=False),
            rt.T_DIR_BUY_FIRST))
        self.assertFalse(rt._strategy_veto_hit(p, trt.ctx(), "unknown"))

    def test_buy_first_vetoed_by_active_sell_verdict(self):
        # dev<0 + 开关开 + 卖出裁决在场 => sell_veto。
        p = trt.params(t_strategy_veto_enabled=True)
        blocked, reason = rt.t_signal_gate(
            p, trt.ctx(last_price=9.85, active_sell_verdict=True), 10.0, True, True)
        self.assertTrue(blocked)
        self.assertIn("sell_veto", reason)

    def test_sell_first_vetoed_by_active_buy_verdict(self):
        # dev>=0 + 开关开 + 买入裁决在场 => buy_veto。
        p = trt.params(t_strategy_veto_enabled=True)
        blocked, reason = rt.t_signal_gate(
            p, trt.ctx(last_price=10.15, active_buy_verdict=True,
                       active_sell_verdict=False), 10.0, False, True)
        self.assertTrue(blocked)
        self.assertIn("buy_veto", reason)

    def test_gate_symmetry_keeps_candidate_b(self):
        # 原 candidate B：缺 fresh 信号仍拦，带未消费 fresh 信号仍放行。
        p = trt.params(t_strategy_veto_enabled=True)
        blocked, reason = rt.t_signal_gate(
            p, trt.ctx(last_price=9.85, fresh_buy_signal_id=""), 10.0, True, True)
        self.assertTrue(blocked)
        self.assertIn("no_fresh_buy_signal", reason)
        blocked, _reason = rt.t_signal_gate(
            p, trt.ctx(last_price=9.85, fresh_buy_signal_id="sig-1"), 10.0, True, True)
        self.assertFalse(blocked)
        # 原 sell_veto：卖出裁决对先卖腿的既有否决不变。
        blocked, reason = rt.t_signal_gate(
            p, trt.ctx(last_price=10.15, active_sell_verdict=True), 10.0, False, True)
        self.assertTrue(blocked)
        self.assertIn("an active exit verdict", reason)
        # 原止损线 guard：离止损线过近仍拦（与开关无关）。
        near = trt.ctx(last_price=9.95, discipline_stop_loss_pct=0.5)
        blocked, reason = rt.t_signal_gate(p, near, 9.90, False, True)
        self.assertTrue(blocked)
        self.assertIn("from the stop lines", reason)

    def test_open_round_sell_first_cancel_on_buy_verdict(self):
        rows = [trt.order_row(rt.KIND_SELL_FIRST, traded=0, terminal=False,
                              order_time=NOW_TS - 5.0)]
        c = trt.ctx(active_buy_verdict=True, orders_today=rows)
        action = rt.t_round_state(
            trt.params(t_strategy_veto_enabled=True), c,
            trt.round_record(direction=rt.T_DIR_SELL_FIRST, first_filled=0))
        self.assertEqual(action["action"], rt.ACTION_CANCEL)
        self.assertIn("strategy_veto_cancel", action["reason"])
        self.assertIs(action["detail"]["order"], rows[0])

    def test_open_round_buy_first_cancel_on_sell_verdict(self):
        rows = [trt.order_row(rt.KIND_BUY_FIRST, traded=0, terminal=False,
                              order_time=NOW_TS - 5.0)]
        c = trt.ctx(active_sell_verdict=True, orders_today=rows)
        action = rt.t_round_state(
            trt.params(t_strategy_veto_enabled=True), c,
            trt.round_record(direction=rt.T_DIR_BUY_FIRST, first_filled=0))
        self.assertEqual(action["action"], rt.ACTION_CANCEL)
        self.assertIn("strategy_veto_cancel", action["reason"])
        self.assertIs(action["detail"]["order"], rows[0])

    def test_veto_switch_off_is_noop(self):
        off = trt.params(t_strategy_veto_enabled=False)
        # t_signal_gate 两向不 veto。
        blocked, _why = rt.t_signal_gate(
            off, trt.ctx(last_price=9.85, active_sell_verdict=True), 10.0, True, True)
        self.assertFalse(blocked)
        blocked, _why = rt.t_signal_gate(
            off, trt.ctx(last_price=10.15, active_buy_verdict=True,
                         active_sell_verdict=False), 10.0, False, True)
        self.assertFalse(blocked)
        # t_round_state 不在途撤。
        rows = [trt.order_row(rt.KIND_SELL_FIRST, traded=0, terminal=False,
                              order_time=NOW_TS - 5.0)]
        action = rt.t_round_state(
            off, trt.ctx(active_buy_verdict=True, orders_today=rows),
            trt.round_record(direction=rt.T_DIR_SELL_FIRST, first_filled=0))
        self.assertEqual(action["action"], rt.ACTION_HOLD)
        self.assertIn("first_leg_still_in_flight", action["reason"])
        # t_accel_reason 不因 active_buy_verdict 返回 verdict。
        legs = {"first_filled": 1000, "first_price": 10.0,
                "pair_filled": 0, "pair_price": None}
        reason = rt.t_accel_reason(
            off, trt.ctx(active_buy_verdict=True, market_state=""),
            trt.round_record(direction=rt.T_DIR_SELL_FIRST), legs, 10.1)
        self.assertEqual(reason, "")

    def test_accel_verdict_on_both_directions(self):
        p = trt.params(t_strategy_veto_enabled=True)
        legs = {"first_filled": 1000, "first_price": 10.0,
                "pair_filled": 0, "pair_price": None}
        sell_first_reason = rt.t_accel_reason(
            p, trt.ctx(active_buy_verdict=True, market_state=""),
            trt.round_record(direction=rt.T_DIR_SELL_FIRST), legs, 10.1)
        self.assertEqual(sell_first_reason, "verdict")
        buy_first_reason = rt.t_accel_reason(
            p, trt.ctx(active_sell_verdict=True, market_state=""),
            trt.round_record(direction=rt.T_DIR_BUY_FIRST), legs, 10.1)
        self.assertEqual(buy_first_reason, "verdict")
        # 正 T 回合遇买入裁决不得加速（只按方向限定）。
        buy_with_buy = rt.t_accel_reason(
            p, trt.ctx(active_buy_verdict=True, active_sell_verdict=False,
                       market_state=""),
            trt.round_record(direction=rt.T_DIR_BUY_FIRST), legs, 10.1)
        self.assertNotEqual(buy_with_buy, "verdict")


class LiveVerdictAndCancelTest(unittest.TestCase):
    """模板层：live["buy_syms"] 接线 + cancel_leg T 豁免。"""

    def test_active_buy_verdict_uses_buy_syms_not_round_signal(self):
        saved_state = copy.deepcopy(mod._STATE)
        saved_params = mod.PARAMS
        try:
            mod._STATE["sent"] = set()
            mod._STATE["live"] = {"day": "", "at": 0.0, "shorts": set(),
                                  "sides": {}, "sell_syms": set(),
                                  "buy_syms": set(), "priced": 0}
            mod._state_live_add(
                "20261223", 1000.0,
                {"short_code": "FC000506", "side": "buy", "symbol": "000506.SZ"})
            live = mod._STATE["live"]
            self.assertIn("000506", live["buy_syms"])
            self.assertNotIn("000506", live["sell_syms"])
            # 卖出 computed 覆盖买入集合（两侧互斥）。
            mod._state_live_add(
                "20261223", 1001.0,
                {"short_code": "SL000506", "side": "sell", "symbol": "000506.SZ"})
            self.assertNotIn("000506", mod._STATE["live"]["buy_syms"])
            self.assertIn("000506", mod._STATE["live"]["sell_syms"])
            # _round_signal_of 在 sent 后返回空，不能拿来做 active_buy_verdict。
            mod._STATE["round_signals"] = {"day": "20261223",
                                           "buy": {"000506": "FC000506"}}
            mod._STATE["sent"] = {("20261223", "000506.SZ", "FC000506")}
            self.assertEqual(
                mod._round_signal_of("000506.SZ", "20261223", "buy"), "")
            # 源码断言：base_ctx 注入 active_buy_verdict 用 buy_syms，不用 _round_signal_of。
            with open(os.path.join(GATEWAY, "qmt_internal_strategy.py"),
                      encoding="utf-8") as fh:
                src = fh.read()
            base = src[src.index("def base_ctx("):]
            idx = base.index('c["active_buy_verdict"]')
            snippet = base[idx:idx + 200]
            self.assertIn("buy_syms", snippet)
            self.assertNotIn("_round_signal_of", snippet.split("\n")[0])
        finally:
            mod._STATE.clear()
            mod._STATE.update(saved_state)
            mod.PARAMS = saved_params

    # 中文：cancel_leg 对 T 短码仍豁免撤单，§SIGNAL-WATCH 不变量零回归。
    def test_cancel_leg_still_exempts_t_shorts(self):
        saved_state = copy.deepcopy(mod._STATE)
        saved = {}
        for name in ("PARAMS", "_trade_session_ok", "_ops_budget_used",
                     "_now_ts", "_cancel", "hhmm_now", "day_key",
                     "rule_is_trading_day", "rule_no_cancel_window"):
            saved[name] = getattr(mod, name, None)
        calls = []
        try:
            mod.PARAMS = {
                "stale_order_sec": 900,
                "close_sweep_from": "",
                "max_ops_per_min": 30,
                "no_cancel_windows": [],
                "non_trading_weekdays": [5, 6],
                "signal_gone_cancel_sec": 30,
                "sell_signal_gone_cancel_sec": 30,
                "t_signal_codes": {
                    "t_buy_first": "TB", "t_buy_first_pair": "TS",
                    "t_close_out": "TC", "t_sell_first": "XB",
                    "t_sell_pair": "XS"},
            }
            mod._STATE.clear()
            mod._STATE.update({
                "ops": [], "cancel_tried": [], "sent": set(), "warned": {},
                "cancel_watch_key": None, "cancel_whys": {},
                "live": {"day": DAY, "at": NOW_TS - 5.0, "shorts": set(),
                         "sides": {}, "sell_syms": set(), "buy_syms": set(),
                         "priced": 1},
                "sig_last": {(DAY, "XB600000"): NOW_TS - 200.0},
                "short_side": {(DAY, "XB600000"): "sell"},
            })
            mod._trade_session_ok = lambda moment=None: (True, "ok")
            mod._ops_budget_used = lambda: 0
            mod._now_ts = lambda: NOW_TS
            mod._cancel = lambda ctx, oid: (calls.append(oid) or True, "ok")
            mod.hhmm_now = lambda moment: "10:30"
            mod.day_key = lambda moment: DAY
            mod.rule_is_trading_day = lambda params, ctx: True
            mod.rule_no_cancel_window = lambda params, ctx: (True, "")
            row = {"order_id": "T-1", "short_code": "XB600000",
                   "symbol": "600000.SH", "side": "sell", "price": 10.0,
                   "qty": 1000, "traded": 0.0, "terminal": False,
                   "order_time": NOW_TS - 5.0}
            done = mod.cancel_leg(None, [row], datetime(2026, 12, 23, 10, 30))
            self.assertEqual(done, [])
            self.assertEqual(calls, [])
        finally:
            mod._STATE.clear()
            mod._STATE.update(saved_state)
            for name, value in saved.items():
                if value is not None:
                    setattr(mod, name, value)


if __name__ == "__main__":
    unittest.main(verbosity=2)
