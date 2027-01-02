# -*- coding: utf-8 -*-
"""§CARRIER-SUPPLY-AND-ENTRY（2026-12-29）载体供给与买入腿观察化回归。

钉死四件事：
  1. `_daily_bars_col` 容忍类数组列（pandas Series / numpy array）并保留 list/dict/str 边界；
  2. `pullback_buy` 只做线位移（写 ctx["_sell_bull_active"]），绝不进入 signals 下单、
     也不再阻断移植战法买单；卖单待确认守卫 sell_pending_blocks_buy 保持有效；
  3. 盒外 `local_executor.decide()` 也不再返回 pullback_buy，但 buy_signals 保留 PB 以算已花预算；
  4. 泵吞吐旋钮覆盖与 fail-closed 开关行为。
"""
import copy
import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")
sys.path.insert(0, GATEWAY)

import local_executor as lex


class _Arr(object):
    """模拟 numpy ndarray / pandas Series 的非 list 可迭代列。"""
    def __init__(self, values):
        self.values = list(values)

    def __len__(self):
        return len(self.values)

    def __iter__(self):
        return iter(self.values)

    def __getitem__(self, idx):
        return self.values[idx]


class _Ctx(object):
    def __init__(self, payload=None):
        self.payload = payload
        self.calls = []

    def get_market_data_ex(self, *args, **kwargs):
        self.calls.append((args, kwargs))
        if callable(self.payload):
            return self.payload(args, kwargs)
        return self.payload if self.payload is not None else {}

    def get_instrument_detail(self, code):
        return None


def _sandbox_module():
    """构建并装载真实沙箱产物（模板缺构建器注入的共享函数）。"""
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
    spec = importlib.util.spec_from_file_location("entry_observation_sandbox", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return out_dir, module


class EntryObservationOnlyTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        # 沙箱产物按进程构建一次，全部用例共享只读模块状态
        cls.dir, cls.mod = _sandbox_module()
        cls.base_params = copy.deepcopy(cls.mod.PARAMS)
        cls.base_state = copy.deepcopy(cls.mod._STATE)
        cls.loaded_params = json.load(
            open(os.path.join(REPO, "qmt_gateway", "local_executor_params.json"),
                 encoding="utf-8"))["params"]

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        # 每组用例前复位 PARAMS/_STATE，避免泵游标与缓存跨用例污染
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(copy.deepcopy(self.base_params))
        self.mod._STATE.clear()
        self.mod._STATE.update(copy.deepcopy(self.base_state))

    def _arr_payload(self, days=("20261225", "20261226")):
        n = len(days)
        return {"000521.SZ": {
            "time": _Arr(days),
            "open": _Arr([10.0] * n),
            "high": _Arr([10.5] * n),
            "low": _Arr([9.5] * n),
            "close": _Arr([10.2] * n),
            "volume": _Arr([100] * n),
            "amount": _Arr([100000.0] * n),
        }}

    # ①–④ 日线类数组列展开与边界形态
    def test_daily_col_expands_non_list_sequence(self):
        mod = self.mod
        entry = self._arr_payload()["000521.SZ"]
        self.assertEqual(mod._daily_bars_col(entry, "close"), [10.2, 10.2])
        self.assertTrue(mod._daily_bars_has_time_column(self._arr_payload(), "000521.SZ"))

    def test_daily_rows_from_non_list_columns_produces_rows(self):
        mod = self.mod
        rows = mod._daily_bars_rows_from_payload(
            self._arr_payload(), "000521.SZ", ["20261225", "20261226"], 100)
        self.assertEqual(len(rows), 2)
        self.assertEqual([r["day"] for r in rows], ["20261225", "20261226"])
        self.assertEqual(rows[0]["volume"], 10000.0)

    def test_daily_fetch_end_to_end_non_list(self):
        mod = self.mod
        ctx = _Ctx(self._arr_payload())
        payload, why = mod._daily_bars_fetch(ctx, "000521.SZ",
                                              datetime(2026, 12, 25),
                                              datetime(2026, 12, 26))
        self.assertEqual(why, "")
        self.assertTrue(payload)
        rows = mod._daily_bars_rows_from_payload(
            payload, "000521.SZ", ["20261225", "20261226"], 100)
        self.assertEqual(len(rows), 2)

    def test_daily_col_edge_shapes(self):
        mod = self.mod
        self.assertEqual(mod._daily_bars_col({"close": {"a": 1}}, "close"), [])
        self.assertEqual(mod._daily_bars_col({"close": "10.2"}, "close"), ["10.2"])
        self.assertEqual(mod._daily_bars_col({"close": b"10.2"}, "close"), [b"10.2"])
        self.assertEqual(mod._daily_bars_col({"close": 10.2}, "close"), [10.2])
        self.assertEqual(mod._daily_bars_col({"close": (10.1, 10.2)}, "close"), [10.1, 10.2])

    def test_daily_rows_need_days_filter_no_fabrication(self):
        mod = self.mod
        rows = mod._daily_bars_rows_from_payload(
            self._arr_payload(), "000521.SZ", ["20261225", "20261230"], 100)
        self.assertEqual(len(rows), 1)
        self.assertEqual(rows[0]["day"], "20261225")

    # ⑤–⑨ buy 身份收口 + 线位移真源 + 卖出守卫
    def _run_one_symbol(self, bull, ported_signal=None, sell_hit=False,
                        pending_sell=False):
        """用隔离夹具跑 _run_round_one_symbol，捕获最终派发的买入信号。"""
        mod = self.mod
        # 本夹具只验 pullback/移植买单与卖出待确认守卫；关闭 idle_exit 腿，
        # 避免 enabled=true 时无 episode 产生的 idle_episode_unknown 跳过记录污染 skipped 断言。
        mod.PARAMS["idle_exit_cfg"] = dict(mod.PARAMS.get("idle_exit_cfg") or {}, enabled=False)
        captured = []
        summary = {"skipped": [], "rule_abstain": {}}
        ctx = {"last_price": 10.0, "position_qty": 0}
        J = {
            "ContextInfo": _Ctx(), "moment": datetime(2026, 12, 29, 10, 30),
            "summary": summary, "positions": {}, "orders": [], "deals": [],
            "day": "20261229", "loss_ok": True, "day_loss": 0.0,
            "day_loss_limit": 1000.0, "emergency": False, "total": 1,
            "held_symbols": set(), "pending_rows": [], "sell_only_set": set(),
            "counter_codes": set(), "deferred_buys": [], "buy_rec_round": {},
            "cash": 100000.0, "rank_on": False,
        }
        ported = {"fake_port": (lambda p, c: ported_signal, "fake_port")} if ported_signal else {}
        if pending_sell:
            # 移植卖出确认窗未通过时置 _sell_pending=True，验证卖单待确认守卫
            ported["fake_sell"] = (
                lambda p, c: {"side": "sell", "kind": "fake_sell",
                              "short_code": "FS1001", "price": 10.0},
                "fake_sell")
        with mock.patch.object(mod, "_run_round_ctx_prep", return_value=(ctx, bull, 1000.0)), \
             mock.patch.object(mod, "_run_round_sell_ladder",
                               return_value=([], sell_hit, set(), bull, 0)), \
             mock.patch.object(mod, "_PORTED_RULES", ported), \
             mock.patch.object(mod, "_go_admitted", return_value=True), \
             mock.patch.object(mod, "_rule_arm_override", return_value="live"), \
             mock.patch.object(mod, "_confirm_sell", return_value=False), \
             mock.patch.object(mod, "_sell_pending_reason", return_value="sell_confirm_pending"), \
             mock.patch.object(mod, "_state_live_add"), \
             mock.patch.object(mod, "_rule_state_note"), \
             mock.patch.object(mod, "_mmacd_obs_kind_enabled", return_value=False), \
             mock.patch.object(mod, "_run_round_after_signals"), \
             mock.patch.object(mod, "_sell_obs_snapshot_emit"), \
             mock.patch.object(mod, "_run_round_buy_signal",
                               side_effect=lambda *a, **k: captured.append(a[3]) or a[10]):
            mod._run_round_one_symbol(J, "000521.SZ")
        return captured, summary

    def test_pullback_never_enters_signals_fallback(self):
        src = open(os.path.join(GATEWAY, "qmt_internal_strategy.py"),
                   encoding="ascii").read()
        self.assertNotIn('signals = [(bull, "live")]', src)
        bull = {"side": "buy", "kind": "pullback_buy", "short_code": "PB1001",
                "price": 10.0, "qty": 100}
        mod = self.mod
        mod.PARAMS["buy_confirm_monotonic_enabled"] = False
        captured, _summary = self._run_one_symbol(bull)
        self.assertEqual(captured, [])

    def test_pullback_does_not_block_ported_live_buy(self):
        bull = {"side": "buy", "kind": "pullback_buy", "short_code": "PB1001",
                "price": 10.0, "qty": 100}
        ported = {"side": "buy", "kind": "n_shape", "short_code": "NS1001",
                  "price": 10.0, "qty": 100}
        self.mod.PARAMS["buy_confirm_monotonic_enabled"] = False
        captured, summary = self._run_one_symbol(bull, ported)
        self.assertEqual(len(captured), 1)
        self.assertEqual(captured[0]["short_code"], "NS1001")
        self.assertEqual(summary["skipped"], [])

    def test_sell_pending_still_blocks_ported_buy(self):
        bull = {"side": "buy", "kind": "pullback_buy", "short_code": "PB1001",
                "price": 10.0, "qty": 100}
        ported = {"side": "buy", "kind": "n_shape", "short_code": "NS1001",
                  "price": 10.0, "qty": 100}
        self.mod.PARAMS["buy_confirm_monotonic_enabled"] = False
        # 已确认卖出（sell_hit）阻断买单
        captured, summary = self._run_one_symbol(bull, None, sell_hit=True)
        self.assertEqual(captured, [])
        # 待确认卖出（_sell_pending）同样阻断买单
        captured2, summary2 = self._run_one_symbol(bull, ported, pending_sell=True)
        self.assertEqual(captured2, [])
        self.assertIn({"short": "NS1001", "reason": "sell_pending_blocks_buy"},
                      summary2["skipped"])

    def test_line_shift_uses_bull_active(self):
        mod = self.mod
        ctx = {"_sell_bull_active": True, "_sell_bull_at": 1000.0}
        shifted = mod._shifted_lines(mod.PARAMS, ctx)
        self.assertEqual(shifted["dir"], mod.PARAMS["sig_shift_dir_long"])
        ctx = {"_sell_bull_active": False, "_sell_bull_at": None}
        shifted_none = mod._shifted_lines(mod.PARAMS, ctx)
        self.assertEqual(shifted_none["dir"], mod.PARAMS["sig_shift_dir_none"])

    def test_local_executor_decide_has_no_pullback(self):
        params = dict(self.loaded_params)
        ctx = {"last_price": 9.8, "ref": 10.0, "volume_ratio": 2.0,
               "bars": [], "bars_closed": [], "position_qty": 0,
               "day": "20261229", "now_ts": 1000.0, "closed_days": set(),
               "hhmm": "103000", "trading_day": True}
        out = lex.Executor(params, None, None, None).decide(ctx)
        kinds = [sig.get("kind") for sig, _mode in out]
        self.assertNotIn("pullback_buy", kinds)

    def test_buy_signals_keeps_pullback_for_spent_budget(self):
        self.assertIn("pullback_buy", self.loaded_params["buy_signals"])
        self.assertEqual(self.loaded_params["signal_codes"]["pullback_buy"], "PB")

    # ⑩–⑫ 泵吞吐参数覆盖与 fail-closed 开关
    def test_pump_respects_max_items_override(self):
        mod = self.mod
        moment = datetime(2026, 12, 28, 10, 0)
        items = [{"code": "%06d.SZ" % (i + 1), "days": ["20261225"]}
                 for i in range(12)]
        mod.PARAMS["daily_bars_upload_enabled"] = True
        mod.PARAMS["daily_bars_need"] = {
            "day": "20261228", "basis": "front", "volume_unit": "share",
            "items": items}
        payload = self._arr_payload()

        def getter(args, kwargs):
            code = args[1][0]
            return {code: payload["000521.SZ"]}

        # 键缺省时守代码层 2 只回退
        mod.PARAMS.pop("daily_bars_pump_max_items", None)
        mod.PARAMS.pop("daily_bars_pump_budget_sec", None)
        ctx = _Ctx(getter)
        self.assertEqual(mod._daily_bars_pump(ctx, moment), 2)
        self.assertEqual(len(ctx.calls), 2)

        # 显式 10 只 / 4s 覆盖生效
        mod._STATE.clear()
        mod._STATE.update(copy.deepcopy(self.base_state))
        mod.PARAMS["daily_bars_pump_max_items"] = 10
        mod.PARAMS["daily_bars_pump_budget_sec"] = 4.0
        ctx2 = _Ctx(getter)
        self.assertEqual(mod._daily_bars_pump(ctx2, moment), 10)
        self.assertEqual(len(ctx2.calls), 10)

        # 上传开关关闭时 fail-closed，零请求
        mod.PARAMS["daily_bars_upload_enabled"] = False
        ctx3 = _Ctx(getter)
        self.assertEqual(mod._daily_bars_pump(ctx3, moment), 0)
        self.assertEqual(ctx3.calls, [])

    def test_bake_throughput_and_flow_interval(self):
        hot = open(os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py"),
                   encoding="utf-8").read()
        self.assertIn('FLOW_SNAP_MIN_INTERVAL_SEC = float(os.environ.get("FLOW_SNAP_MIN_INTERVAL_SEC", "600"))', hot)
        self.assertEqual(self.loaded_params["flow_snapshot_ttl_sec"], 2700)
        self.assertEqual(float(self.loaded_params["daily_bars_pump_budget_sec"]), 8.0)
        self.assertEqual(int(self.loaded_params["daily_bars_pump_max_items"]), 20)


if __name__ == "__main__":
    unittest.main()
