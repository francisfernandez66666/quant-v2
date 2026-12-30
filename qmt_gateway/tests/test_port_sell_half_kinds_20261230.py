# test_port_sell_half_kinds_20261230.py — D4 移植全仓卖 kind 白名单降半（2026-12-30）。
#
# 覆盖：
#   1. baked PARAMS["port_sell_half_kinds"] == ["high_churn"]；
#   2. 002368 形态：high_churn 全仓卖（盈利且离日低远）→ half 100 留 200；
#   3. dragon（原豁免）→ pass；近低先 defer（超轮次走 near_low_half）；
#   4. 部分腿不被本闸管；空列表回滚旧行为；浮亏仍走原盈利闸 pnl_half。
#
# 直接加载 qmt_internal_strategy.py（与既有 sell_window 测试同 importlib 方式）。
import importlib.util
import json
import os
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GW_DIR = os.path.dirname(HERE)
REPO = os.path.dirname(GW_DIR)
STRATEGY = os.path.join(GW_DIR, "qmt_internal_strategy.py")
PARAMS_JSON = os.path.join(GW_DIR, "local_executor_params.json")

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_port_sell_half_20261230", STRATEGY)
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)


def _baked_params():
    with open(PARAMS_JSON, "r", encoding="utf-8") as fh:
        data = json.load(fh)
    params = data.get("params", data)
    return dict(params)


class PortSellHalfKinds20261230Test(unittest.TestCase):
    def setUp(self):
        self.saved_state = dict(mod._STATE)
        self.saved_params = dict(mod.PARAMS)
        self.saved_ported = dict(mod._PORTED_RULES)
        mod._STATE.clear()
        mod._STATE.update({"port_sell_tally": {}, "port_sell_defer": {}})
        mod.PARAMS.clear()
        mod.PARAMS.update(_baked_params())
        mod._PORTED_RULES.clear()
        for kind in ("high_churn", "dragon", "dragon_return",
                     "leader_decay", "leader_decay_v2"):
            mod._PORTED_RULES[kind] = (lambda params, ctx: None, kind)

    def tearDown(self):
        mod._PORTED_RULES.clear()
        mod._PORTED_RULES.update(self.saved_ported)
        mod.PARAMS.clear()
        mod.PARAMS.update(self.saved_params)
        mod._STATE.clear()
        mod._STATE.update(self.saved_state)

    def _signal(self, kind="high_churn", qty=300):
        return {"kind": kind, "short_code": "HC002368", "qty": qty,
                "side": "sell"}

    def _ctx(self, **overrides):
        base = {"symbol": "002368", "position_qty": 300,
                "last_price": 18.11, "day_low": 16.76,
                "position_cost": 17.12, "can_use_qty": 300}
        base.update(overrides)
        return base

    def test_baked_default_list(self):
        self.assertEqual(mod.PARAMS["port_sell_half_kinds"], ["high_churn"])

    def test_002368_high_churn_degrades_to_half(self):
        action, qty, reason = mod._port_sell_guard(
            mod.PARAMS, self._ctx(), self._signal(), "20261230")
        self.assertEqual(action, "half")
        self.assertEqual(qty, 100)
        self.assertEqual(reason, "port_sell_kind_half")

    def test_exempt_dragon_passes(self):
        action, qty, reason = mod._port_sell_guard(
            mod.PARAMS, self._ctx(), self._signal(kind="dragon"),
            "20261230")
        self.assertEqual((action, qty, reason), ("pass", None, ""))

    def test_near_low_defer_takes_priority(self):
        ctx = self._ctx(last_price=16.90)
        action, qty, reason = mod._port_sell_guard(
            mod.PARAMS, ctx, self._signal(), "20261230")
        self.assertEqual((action, qty), ("defer", None))
        self.assertEqual(reason, "port_sell_near_low")
        max_rounds = int(mod.PARAMS["port_sell_near_low_max_rounds"])
        for _ in range(max_rounds - 1):
            mod._port_sell_guard(mod.PARAMS, ctx, self._signal(), "20261230")
        action, qty, reason = mod._port_sell_guard(
            mod.PARAMS, ctx, self._signal(), "20261230")
        self.assertEqual(action, "half")
        self.assertEqual(reason, "port_sell_near_low_half")

    def test_partial_leg_not_governed(self):
        ctx = self._ctx(position_qty=600)
        action, qty, reason = mod._port_sell_guard(
            mod.PARAMS, ctx, self._signal(qty=300), "20261230")
        self.assertEqual((action, qty, reason), ("pass", None, ""))

    def test_empty_list_rolls_back_to_pass(self):
        mod.PARAMS["port_sell_half_kinds"] = []
        action, qty, reason = mod._port_sell_guard(
            mod.PARAMS, self._ctx(), self._signal(), "20261230")
        self.assertEqual((action, qty, reason), ("pass", None, ""))

    def test_underwater_still_uses_pnl_gate(self):
        mod.PARAMS["port_sell_half_kinds"] = []
        ctx = self._ctx(position_cost=19.0)
        action, qty, reason = mod._port_sell_guard(
            mod.PARAMS, ctx, self._signal(), "20261230")
        self.assertEqual(action, "half")
        self.assertEqual(reason, "port_sell_pnl_half")


if __name__ == "__main__":
    unittest.main()
