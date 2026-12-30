# test_sell_window_tp_10min_20261230.py — D6 止盈两腿观察窗 10 分钟（2026-12-30）。
#
# 覆盖：
#   1. baked 默认：take_profit/take_profit_clear 均 10，通用 15、stop_loss 5、cap 30；
#   2. take_profit 599s False / 600s True；take_profit_clear 599s False / 600s True；
#   3. 通用 reduce 仍 15 分钟；stop_loss 仍 5 分钟；
#   4. 删除 take_profit 键回落通用 15 分钟（回滚路径）；
#   5. _confirm_sell 六参签名 / 5 处调用 / rebound=False 1 处锚不变。
#
# 全部时间用固定 UTC+8 epoch，不依赖宿主机时区（TZ=UTC 必绿）。
import importlib.util
import json
import os
import unittest
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
GW_DIR = os.path.dirname(HERE)
STRATEGY = os.path.join(GW_DIR, "qmt_internal_strategy.py")
PARAMS_JSON = os.path.join(GW_DIR, "local_executor_params.json")
CN = timezone(timedelta(hours=8))

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_tp_10min_20261230", STRATEGY)
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)


def _baked_params():
    with open(PARAMS_JSON, "r", encoding="utf-8") as fh:
        data = json.load(fh)
    return dict(data.get("params", data))


def _cn_epoch(h, m, s):
    return datetime(2026, 12, 30, h, m, s, tzinfo=CN).timestamp()


class SellWindowTp10Min20261230Test(unittest.TestCase):
    DAY = "20261230"
    SYM = "000007.SZ"

    def setUp(self):
        self.saved = dict(mod.PARAMS)
        self.saved_state = dict(mod._STATE)
        mod.PARAMS.clear()
        mod.PARAMS.update(_baked_params())
        mod.PARAMS.update({
            "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
            "sell_confirm_close_reserve_min": 5,
            "sell_confirm_rebound_pct": 0.7,
            "sell_confirm_reset_buffer_pct": 0.5,
        })
        mod._STATE.clear()
        mod._STATE.update({"sell_obs": {}, "sell_obs_day": "", "warned": {}})

    def tearDown(self):
        mod.PARAMS.clear()
        mod.PARAMS.update(self.saved)
        mod._STATE.clear()
        mod._STATE.update(self.saved_state)

    def _reset_obs(self):
        mod._STATE.update({"sell_obs": {}, "sell_obs_day": ""})

    def _call(self, kind, t, last=8.0, rebound=True):
        return mod._confirm_sell(self.DAY, self.SYM, kind, t, last,
                                 rebound=rebound)

    def test_baked_window_defaults(self):
        p = _baked_params()
        self.assertEqual(float(p["sell_confirm_window_min_take_profit"]), 10.0)
        self.assertEqual(float(p["sell_confirm_window_min_take_profit_clear"]), 10.0)
        self.assertEqual(float(p["sell_confirm_window_min"]), 15.0)
        self.assertEqual(float(p["sell_confirm_window_min_stop_loss"]), 5.0)
        self.assertEqual(float(p["sell_confirm_window_cap_min"]), 30.0)

    def test_take_profit_window_599_false_600_true(self):
        t0 = _cn_epoch(10, 0, 0)
        self.assertFalse(self._call("take_profit", t0))
        self.assertFalse(self._call("take_profit", t0 + 599.0))
        self.assertTrue(self._call("take_profit", t0 + 600.0))

    def test_take_profit_clear_window_599_false_600_true(self):
        t0 = _cn_epoch(10, 0, 0)
        self.assertFalse(self._call("take_profit_clear", t0, rebound=False))
        self.assertFalse(self._call("take_profit_clear", t0 + 599.0,
                                    rebound=False))
        self.assertTrue(self._call("take_profit_clear", t0 + 600.0,
                                   rebound=False))

    def test_generic_reduce_still_15min(self):
        t0 = _cn_epoch(10, 0, 0)
        self.assertFalse(self._call("reduce", t0))
        self.assertFalse(self._call("reduce", t0 + 599.0))
        self.assertFalse(self._call("reduce", t0 + 899.0))
        self.assertTrue(self._call("reduce", t0 + 900.0))

    def test_stop_loss_still_5min(self):
        t0 = _cn_epoch(10, 0, 0)
        self.assertFalse(self._call("stop_loss", t0))
        self.assertFalse(self._call("stop_loss", t0 + 299.0))
        self.assertTrue(self._call("stop_loss", t0 + 300.0))

    def test_leg_key_fallback_to_generic(self):
        mod.PARAMS.pop("sell_confirm_window_min_take_profit", None)
        t0 = _cn_epoch(10, 0, 0)
        self.assertFalse(self._call("take_profit", t0))
        self.assertFalse(self._call("take_profit", t0 + 899.0))
        self.assertTrue(self._call("take_profit", t0 + 900.0))

    def test_confirm_sell_signature_and_calls_unchanged(self):
        with open(STRATEGY, "r", encoding="utf-8") as fh:
            src = fh.read()
        self.assertEqual(
            src.count("def _confirm_sell(day, symbol, kind, now, last, rebound=True):"),
            1)
        self.assertEqual(
            src.count("_confirm_sell(day, symbol, kind, now_ts, last"),
            5)
        self.assertEqual(
            src.count("_confirm_sell(day, symbol, kind, now_ts, last, rebound=False)"),
            1)


if __name__ == "__main__":
    unittest.main()
