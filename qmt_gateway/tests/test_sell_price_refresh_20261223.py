# test_sell_price_refresh_20261223.py -- §400 卖出腿发单前实时刷新限价行为锁
# (2026-12-23)。
#
# 覆盖：
#   1. fresh 不可读 / 阈值缺失 fail-closed 拒发（绝不回退旧快照价）；
#   2. 快照价缺失用 fresh；偏离 > 阈值刷新；<= 阈值保持快照价；
#   3. 开关 false 回滚旧行为且不调 _fresh_tick_of；
#   4. _fresh_tick_of 绕过 tick_snapshot 整轮快照；
#   5. 刷新后 price/amount 同步、remark 的 p<price*100> 一致；
#   6. 刷新价仍经 _clamp_sell_price 夹板（来源 instrument）；
#   7. T 腿卖单（_apply_t_action）同样刷新 + 夹板，fresh 不可读记 skip 不发单。
import copy
import importlib.util
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
sys.path.insert(0, GATEWAY)

import local_executor as lex  # noqa: E402

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_sell_refresh_20261223",
    os.path.join(GATEWAY, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)


def _raw_tick(price, prev_close=None):
    """QMT get_full_tick 的原始行形状（normalize_tick 吃 camelCase）。"""
    return {"lastPrice": price, "lastClose": prev_close or price,
            "open": price, "high": price, "low": price,
            "volume": 1000, "amount": price * 1000,
            "askPrice": [price + 0.01], "bidPrice": [price - 0.01]}


class FakeContext(object):
    """最小 ContextInfo：get_full_tick / get_instrument_detail 可配。"""

    def __init__(self, ticks=None, detail=None, fail=False):
        self.ticks = ticks or {}
        self.detail = detail
        self.fail = fail
        self.calls = []

    def get_full_tick(self, codes):
        self.calls.append(list(codes))
        if self.fail:
            raise RuntimeError("fresh tick failed")
        out = {}
        for code in codes:
            if code in self.ticks:
                out[code] = self.ticks[code]
        return out

    def get_instrument_detail(self, code):
        return self.detail


class PureRefreshRuleTest(unittest.TestCase):
    """B2 纯判定函数：所有分支逐条锁。"""

    def test_unavailable_fresh_refuses_sell(self):
        p = {"sell_price_stale_dev_pct": 0.5}
        for fresh in (None, 0, 0.0, -1.5):
            px, ok, why, dev = mod._sell_price_refresh(p, 138.98, fresh)
            self.assertIsNone(px)
            self.assertFalse(ok)
            self.assertEqual(why, "sell_price_refresh_unavailable")
            self.assertEqual(dev, 0.0)

    def test_missing_threshold_refuses_sell(self):
        for p in ({}, {"sell_price_stale_dev_pct": None},
                  {"sell_price_stale_dev_pct": -0.5}):
            px, ok, why, dev = mod._sell_price_refresh(p, 138.98, 141.30)
            self.assertIsNone(px)
            self.assertFalse(ok)
            self.assertEqual(why, "sell_price_refresh_cfg_missing")
            self.assertEqual(dev, 0.0)

    def test_snapshot_price_missing_uses_fresh(self):
        p = {"sell_price_stale_dev_pct": 0.5}
        for snap in (None, 0, 0.0, -1.0):
            px, ok, why, dev = mod._sell_price_refresh(p, snap, 141.30)
            self.assertEqual(px, 141.30)
            self.assertTrue(ok)
            self.assertEqual(why, "sell_price_refreshed")
            self.assertEqual(dev, 0.0)

    def test_deviation_above_pct_refreshes(self):
        px, ok, why, dev = mod._sell_price_refresh(
            {"sell_price_stale_dev_pct": 0.5}, 138.98, 141.30)
        self.assertEqual(px, 141.30)
        self.assertTrue(ok)
        self.assertEqual(why, "sell_price_refreshed")
        self.assertAlmostEqual(dev, 1.6693, places=3)

    def test_within_pct_keeps_snapshot(self):
        px, ok, why, dev = mod._sell_price_refresh(
            {"sell_price_stale_dev_pct": 0.5}, 138.98, 139.10)
        self.assertEqual(px, 138.98)
        self.assertTrue(ok)
        self.assertEqual(why, "sell_price_unchanged")
        self.assertAlmostEqual(dev, 0.0863, places=3)


class RefreshWiringTest(unittest.TestCase):
    """模板层接线：开关 / 快照旁路 / 价格金额同步 / 夹板 / T 腿。"""

    def setUp(self):
        self.saved_params = mod.PARAMS
        self.saved_state = copy.deepcopy(mod._STATE)
        self.saved_fresh = mod._fresh_tick_of
        self.had_norm = hasattr(mod, "normalize_tick")
        self.saved_norm = getattr(mod, "normalize_tick", None)
        self.saved_place = mod._place
        mod.normalize_tick = lex.normalize_tick
        mod.PARAMS = {"sell_price_refresh_enabled": True,
                      "sell_price_stale_dev_pct": 0.5,
                      "signal_codes": {}}
        mod._STATE["tick_snapshot"] = {}
        mod._STATE["tick_snapshot_round"] = None
        mod._STATE["round_moment"] = None
        mod._STATE["sent"] = set()

    def tearDown(self):
        mod.PARAMS = self.saved_params
        mod._fresh_tick_of = self.saved_fresh
        mod._place = self.saved_place
        if self.had_norm:
            mod.normalize_tick = self.saved_norm
        else:
            delattr(mod, "normalize_tick")
        mod._STATE.clear()
        mod._STATE.update(self.saved_state)

    def test_refresh_switch_off_noop(self):
        calls = []

        def fake_fresh(ctx, symbol):
            calls.append(symbol)
            return {"last_price": 170.0}

        old = mod._fresh_tick_of
        mod._fresh_tick_of = fake_fresh
        try:
            mod.PARAMS["sell_price_refresh_enabled"] = False
            sig = {"symbol": "300489.SZ", "price": 138.98, "qty": 100,
                   "amount": 13898.0, "short_code": "SL300489"}
            out, ok, why = mod._apply_sell_price_refresh(
                FakeContext(), "300489.SZ", sig,
                {"last_price": 138.98, "day": "20261223"})
            self.assertIs(out, sig)
            self.assertTrue(ok)
            self.assertEqual(why, "")
            self.assertEqual(calls, [])
            self.assertEqual(out["price"], 138.98)
        finally:
            mod._fresh_tick_of = old

    def test_fresh_tick_bypasses_snapshot(self):
        mod._STATE["tick_snapshot"] = {
            "300489.SZ": {"last_price": 138.98, "prev_close": 130.0}}
        mod._STATE["tick_snapshot_round"] = "R1"
        mod._STATE["round_moment"] = "R1"
        cctx = FakeContext(ticks={"300489.SZ": _raw_tick(141.30, 130.0)})
        # 整轮快照仍是旧价。
        self.assertEqual(mod._tick_of(cctx, "300489.SZ")["last_price"], 138.98)
        fresh = mod._fresh_tick_of(cctx, "300489.SZ")
        self.assertEqual(fresh["last_price"], 141.30)
        self.assertEqual(fresh["prev_close"], 130.0)
        # 异常/非 dict/缺行均返回 {}。
        self.assertEqual(
            mod._fresh_tick_of(FakeContext(fail=True), "300489.SZ"), {})

        class BadCtx(object):
            def get_full_tick(self, codes):
                return ["not-a-dict"]

        self.assertEqual(mod._fresh_tick_of(BadCtx(), "300489.SZ"), {})
        self.assertEqual(mod._fresh_tick_of(object(), "300489.SZ"), {})

    def test_signal_price_and_amount_updated(self):
        cctx = FakeContext(ticks={"300489.SZ": _raw_tick(141.30, 130.0)})
        sig = {"symbol": "300489.SZ", "price": 138.98, "qty": 100,
               "amount": 13898.0, "short_code": "SL300489"}
        out, ok, why = mod._apply_sell_price_refresh(
            cctx, "300489.SZ", sig,
            {"last_price": 138.98, "day": "20261223"})
        self.assertTrue(ok)
        self.assertEqual(why, "sell_price_refreshed")
        self.assertEqual(out["price"], 141.30)
        self.assertEqual(out["amount"], round(100 * 141.30, 2))
        # 原 signal 不被就地改写。
        self.assertEqual(sig["price"], 138.98)
        # remark 的 p 段与刷新价一致（p<price*100>）。
        remark = lex.build_remark(
            out["short_code"], sig_price=out["price"], limit_src="instrument")
        self.assertIn("p14130", remark)
        # 接线顺序：refresh 必须早于 clamp，且在 _place 之前。
        with open(os.path.join(GATEWAY, "qmt_internal_strategy.py"),
                  encoding="utf-8") as fh:
            src = fh.read()
        sell_fn = src[src.index("def _run_round_sell_order("):]
        sell_fn = sell_fn[:sell_fn.index("\ndef ")]
        ref_at = sell_fn.index(
            "_apply_sell_price_refresh(ContextInfo, symbol, signal, ctx)")
        clamp_at = sell_fn.index("_clamp_sell_price(")
        self.assertLess(ref_at, clamp_at)

    # 中文：刷新价越涨跌停板时仍由 _clamp_sell_price 夹回，来源 instrument。
    def test_board_clamp_still_applies(self):
        cctx = FakeContext(
            ticks={"300489.SZ": _raw_tick(141.30, 130.0)},
            detail={"UpStopPrice": 140.00, "DownStopPrice": 117.00})
        sig = {"symbol": "300489.SZ", "price": 138.98, "qty": 100,
               "amount": 13898.0, "short_code": "SL300489"}
        out, ok, _why = mod._apply_sell_price_refresh(
            cctx, "300489.SZ", sig,
            {"last_price": 138.98, "day": "20261223"})
        self.assertTrue(ok)
        self.assertEqual(out["price"], 141.30)
        clamped, src = mod._clamp_sell_price(
            cctx, "300489.SZ", out["price"],
            {"day": "20261223", "prev_close": 130.0})
        self.assertEqual(clamped, 140.00)
        self.assertEqual(src, "instrument")

    # 中文：T 腿卖单在开关开时同样刷新 + 夹板；fresh 不可读记 skip 且不发单。
    def test_t_sell_leg_refresh_applies(self):
        placed = []
        mod._place = lambda ctx, sig: (placed.append(dict(sig)) or True, "ok")
        mod._STATE["tick_snapshot"] = {
            "300489.SZ": {"last_price": 138.98, "prev_close": 130.0}}
        mod._STATE["tick_snapshot_round"] = "R1"
        mod._STATE["round_moment"] = "R1"
        cctx = FakeContext(
            ticks={"300489.SZ": _raw_tick(141.30, 130.0)},
            detail={"UpStopPrice": 140.00, "DownStopPrice": 117.00})
        summary = {"placed": [], "skipped": [], "cancelled": [], "reason": ""}
        actions = {"open": 0, "balance": 0, "cancel": 0, "close": 0, "hold": 0}
        skips = {}
        act = {"action": "balance_leg", "side": "sell", "qty": 100,
               "short_code": "TS300489"}
        mod._apply_t_action(cctx, act, None, "300489.SZ", "20261223",
                            summary, actions, skips)
        self.assertEqual(len(placed), 1)
        self.assertEqual(placed[0]["price"], 140.00)
        self.assertEqual(placed[0]["amount"], round(140.00 * 100, 2))
        self.assertEqual(actions["balance"], 1)
        # fresh 不可读：fail-closed 记 skip，不发单。
        placed.clear()
        mod._STATE["sent"] = set()
        cctx_fail = FakeContext(fail=True,
                                detail={"UpStopPrice": 140.00,
                                        "DownStopPrice": 117.00})
        mod._apply_t_action(cctx_fail, act, None, "300489.SZ", "20261223",
                            summary, actions, skips)
        self.assertEqual(placed, [])
        self.assertEqual(skips.get("sell_price_refresh_unavailable"), 1)


if __name__ == "__main__":
    unittest.main(verbosity=2)
