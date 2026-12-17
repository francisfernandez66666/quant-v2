# -*- coding: utf-8 -*-
"""§DRAGON-UPSTOP-FIX（2026-12-17）盒内权威板价/缓存/上下文/限价锁。

背景：2026-07-06 起沪深主板 ST 涨跌幅 10%（双创 ST 20%、北交 ST 30%），ST 与同板块
普通股同档、没有独立 ST 板宽；盒内唯一权威是 get_instrument_detail 的
UpStopPrice/DownStopPrice。precalc 只有当日 *_day 匹配时才可兜底，旧日 up_stop
绝不冒充当日报价。本文件钉死：
  1. instrument 权威优先，旧日 precalc up_stop 不采用；
  2. instrument 不可用时仅当日 *_day 的 precalc 兜底；
  3. 旧日/无 day 匹配不采用；
  4. 同 (day, symbol) 只调用一次 get_instrument_detail（含失败负缓存），跨日清空；
  5. build_context 返回 up_stop/down_stop/name，ST 名称能触发 rules_t 禁 T；
  6. `_limit_pct_of` / `_clamp_sell_price` 不再回退 `t_limit_pct_st`。
"""
import importlib.util
import os
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")
sys.path.insert(0, GATEWAY)

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_board_authority", os.path.join(GATEWAY, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)

_SANDBOX = None


def _sandbox_module():
    """Build and load the real box artifact (template lacks injected shared fns)."""
    # 沙箱产物按模块进程缓存，只构建/装载一次（跨用例复用同一产物）
    global _SANDBOX
    if _SANDBOX is not None:
        return _SANDBOX
    out_dir = tempfile.mkdtemp()
    proc = subprocess.run([sys.executable, BUILDER, "--target", "sandbox",
                           "--out-dir", out_dir],
                          capture_output=True, text=True, cwd=REPO)
    if proc.returncode != 0:
        raise AssertionError("sandbox build failed: %s" % (proc.stdout + proc.stderr)[-800:])
    path = ""
    for token in proc.stdout.replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    if not path:
        raise AssertionError("sandbox build printed no artifact= line")
    spec = importlib.util.spec_from_file_location("board_authority_sandbox", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    _SANDBOX = module
    return module


def _load_rules_t_base():
    path = os.path.join(HERE, "test_rules_t.py")
    spec = importlib.util.spec_from_file_location("rules_t_base_for_board", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class _InstCtx(object):
    """ContextInfo stub exposing only get_instrument_detail (with call counter)."""

    def __init__(self, detail=None, raises=False):
        self._detail = detail
        self._raises = raises
        self.calls = 0

    def get_instrument_detail(self, code):
        self.calls += 1
        if self._raises:
            raise RuntimeError("instrument api failed")
        if self._detail is None:
            return None
        return dict(self._detail)


class BoardAuthorityTests(unittest.TestCase):
    def setUp(self):
        mod._STATE["board_day"] = ""
        mod._STATE["board_meta"] = {}

    def test_instrument_authority_wins_over_old_precalc(self):
        ctx = _InstCtx({"UpStopPrice": 7.67, "DownStopPrice": 6.27,
                        "InstrumentName": "天融信"})
        pre = {"up_stop": 6.97, "up_stop_day": "20261216",
               "down_stop": 6.16, "down_stop_day": "20261216",
               "name": "旧名"}
        up, down, name = mod._resolve_board_limits(ctx, "002212", "20261217", pre)
        self.assertEqual((up, down, name), (7.67, 6.27, "天融信"))

    def test_precalc_same_day_fallback_only_when_instrument_missing(self):
        ctx = _InstCtx(raises=True)
        pre = {"up_stop": 7.67, "up_stop_day": "20261217",
               "down_stop": 6.27, "down_stop_day": "20261217",
               "name": "预计算名"}
        up, down, name = mod._resolve_board_limits(ctx, "002212", "20261217", pre)
        self.assertEqual((up, down, name), (7.67, 6.27, "预计算名"))

    def test_per_side_independence_between_instrument_and_precalc(self):
        ctx = _InstCtx({"UpStopPrice": 7.67})
        pre = {"up_stop": 6.97, "up_stop_day": "20261216",
               "down_stop": 6.27, "down_stop_day": "20261217"}
        up, down, _name = mod._resolve_board_limits(ctx, "002212", "20261217", pre)
        self.assertEqual((up, down), (7.67, 6.27))
        self.assertNotEqual(up, 6.97)

    def test_old_or_dayless_precalc_is_never_used(self):
        ctx = _InstCtx(raises=True)
        for pre in ({"up_stop": 6.97, "up_stop_day": "20261216",
                     "down_stop": 6.16, "down_stop_day": "20261216"},
                    {"up_stop": 6.97, "down_stop": 6.16}):
            mod._STATE["board_day"] = ""
            mod._STATE["board_meta"] = {}
            up, down, _name = mod._resolve_board_limits(ctx, "002212", "20261217", pre)
            self.assertIsNone(up)
            self.assertIsNone(down)
        # 按侧独立兜底：up 当日匹配可用、down 是昨日旧行 ⇒ 只取 up，down 仍 None
        mod._STATE["board_day"] = ""
        mod._STATE["board_meta"] = {}
        up, down, _name = mod._resolve_board_limits(ctx, "002212", "20261217", {
            "up_stop": 6.97, "up_stop_day": "20261217",
            "down_stop": 6.16, "down_stop_day": "20261216"})
        self.assertEqual(up, 6.97)
        self.assertIsNone(down)

    def test_cache_hit_once_per_symbol_day_and_reset_on_new_day(self):
        ctx = _InstCtx({"UpStopPrice": 7.67, "DownStopPrice": 6.27,
                        "AbbrevName": "天融信"})
        up1, down1, name1 = mod._resolve_board_limits(ctx, "002212", "20261217", {})
        up2, down2, name2 = mod._resolve_board_limits(ctx, "002212", "20261217", {})
        self.assertEqual((up1, down1, name1), (up2, down2, name2))
        self.assertEqual(ctx.calls, 1, "same (day,symbol) must hit the cache")
        ctx._detail = {"UpStopPrice": 8.88, "DownStopPrice": 6.66,
                       "AbbrevName": "新名"}
        up3, _d3, name3 = mod._resolve_board_limits(ctx, "002212", "20261217", {})
        self.assertEqual(up3, 7.67, "same-day cache must not refetch")
        self.assertEqual(name3, "天融信")
        up4, down4, name4 = mod._resolve_board_limits(ctx, "002212", "20261218", {})
        self.assertEqual(ctx.calls, 2, "a new trade day clears the cache")
        self.assertEqual((up4, down4, name4), (8.88, 6.66, "新名"))

    def test_negative_cache_is_kept_for_the_day(self):
        ctx = _InstCtx(raises=True)
        u1, d1, n1 = mod._resolve_board_limits(ctx, "600001", "20261217", {})
        u2, d2, n2 = mod._resolve_board_limits(ctx, "600001", "20261217", {})
        self.assertEqual((u1, d1, n1), (None, None, ""))
        self.assertEqual((u2, d2, n2), (None, None, ""))
        self.assertEqual(ctx.calls, 1, "failed reads are negative-cached too")

    def test_instrument_up_stop_and_limit_prices_contracts_kept(self):
        only_up = _InstCtx({"UpStopPrice": 13.53})
        self.assertEqual(mod._instrument_up_stop(only_up, "000001.SZ"), 13.53)
        self.assertIsNone(mod._instrument_limit_prices(only_up, "000001.SZ"))
        both = _InstCtx({"UpStopPrice": 13.53, "DownStopPrice": 11.07})
        self.assertEqual(mod._instrument_limit_prices(both, "000001.SZ"), (13.53, 11.07))

    # DRAGON-UPSTOP-FIX：_limit_pct_of/_clamp_sell_price 不得回退旧 t_limit_pct_st 兜底
    def test_limit_pct_of_and_clamp_never_fall_back_to_t_limit_pct_st(self):
        self.assertNotIn("t_limit_pct_st", mod.PARAMS)
        self.assertIsNone(mod._limit_pct_of(None))
        self.assertIsNone(mod._limit_pct_of({"limit_pct": None}))
        self.assertIsNone(mod._limit_pct_of({"limit_pct": 0}))
        self.assertEqual(mod._limit_pct_of({"limit_pct": 9.9}), 9.9)
        old_plan = mod.PARAMS.get("tp_plan")
        try:
            mod.PARAMS["tp_plan"] = {"20261217": {"000680": {
                "manual": True, "limit_pct": None, "prev_close": 8.8}}}
            got, src = mod._clamp_sell_price(
                _InstCtx(raises=True), "000680", 9.5,
                {"day": "20261217", "prev_close": 8.8})
            self.assertEqual((got, src), (None, "none"))
        finally:
            mod.PARAMS["tp_plan"] = old_plan

    def test_build_context_exposes_name_and_authoritative_board(self):
        class _Ctx(object):
            def __init__(self):
                self._inst = _InstCtx({"UpStopPrice": 7.67, "DownStopPrice": 6.27,
                                       "InstrumentName": "*ST测试"})

            def get_instrument_detail(self, code):
                return self._inst.get_instrument_detail(code)

            def get_full_tick(self, codes):
                return {codes[0]: {"lastPrice": 7.1, "lastClose": 6.97, "open": 7.0,
                                   "high": 7.2, "low": 6.9, "volume": 100000,
                                   "amount": 710000.0, "askPrice": [7.11],
                                   "bidPrice": [7.1]}}

            def get_market_data_ex(self, *args, **kwargs):
                return {}

        # 行为腿必须对真构建产物取证（模板缺构建器注入的 normalize_tick）。
        smod = _sandbox_module()
        old_precalc = smod.PARAMS.get("precalc")
        smod._STATE["board_day"] = ""
        smod._STATE["board_meta"] = {}
        try:
            smod.PARAMS["precalc"] = {"000417": {
                "up_stop": 6.97, "up_stop_day": "20261216", "name": "旧名"}}
            built = smod.build_context(_Ctx(), "000417",
                                       datetime(2026, 12, 17, 10, 30, 0),
                                       [], {}, 100000.0)
        finally:
            smod.PARAMS["precalc"] = old_precalc
        self.assertEqual(built.get("up_stop"), 7.67)
        self.assertEqual(built.get("down_stop"), 6.27)
        self.assertEqual(built.get("name"), "*ST测试")
        # ST 名称能触发 rules_t 的 ST 禁 T（不再因 ctx 缺 name 而失效）
        rt_base = _load_rules_t_base()
        allowed, reason = rt_base.rt.t_gate_open(
            rt_base.params(), rt_base.ctx(name=built["name"]))
        self.assertFalse(allowed)
        self.assertIn("ST_or_delisting_name", reason)


if __name__ == "__main__":
    unittest.main()
