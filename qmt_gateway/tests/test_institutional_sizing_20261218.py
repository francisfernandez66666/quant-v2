# test_institutional_sizing_20261218.py — §365 P3 B1/B2 行为锁（2026-12-18）。
#
# B1 盈利加仓（金字塔）：武装/次数/规模上限/同票当日豁免与 tp_rebuy_block 仍拦；
# B2 亏损禁止加仓：rules_sizing.side_buy_allowed 仅 add 生效、阈值/缺读数回退。
import importlib.util
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")
sys.path.insert(0, GATEWAY)
sys.path.insert(0, os.path.join(REPO, "qmt_gateway"))

import local_executor as lex  # noqa: E402
import rules_sizing as rs  # noqa: E402

DAY = "20261218"
SYM = "600000.SH"
MOMENT = datetime(2026, 12, 18, 10, 0, 0,
                  tzinfo=timezone(timedelta(hours=8)))


def _build(out_dir):
    proc = subprocess.run([sys.executable, BUILDER, "--target", "sandbox",
                           "--out-dir", out_dir],
                          capture_output=True, text=True, cwd=REPO)
    path = ""
    for token in (proc.stdout + proc.stderr).replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    return proc.returncode, proc.stdout + proc.stderr, path


def _load(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class B2LossGuardTest(unittest.TestCase):
    def setUp(self):
        self.p = dict(lex.PARAMS)
        self.ctx = {"symbol": SYM, "hhmm": "10:00", "position_cost": 10.0,
                    "last_price": 9.4}

    def _allowed(self, intent="add", **cover):
        p = dict(self.p)
        p.update({k: v for k, v in cover.items() if k in p or True})
        c = dict(self.ctx)
        for k in ("add_loss_guard_enabled", "add_loss_guard_loss_pct",
                  "position_cost", "last_price"):
            if k in cover:
                if k.startswith("add_loss_guard"):
                    p[k] = cover[k]
                else:
                    c[k] = cover[k]
        return rs.side_buy_allowed(p, c, {"entry_style": "left"}, intent,
                                   1000, False, False, False, "10:00")

    def test_disabled_or_zero_threshold_keeps_old(self):
        ok, why = self._allowed()
        self.assertTrue(ok, why)
        ok, _ = self._allowed(add_loss_guard_enabled=True,
                              add_loss_guard_loss_pct=0.0)
        self.assertTrue(ok)

    def test_loss_at_threshold_blocks_add_only(self):
        ok, why = self._allowed(add_loss_guard_enabled=True,
                                add_loss_guard_loss_pct=5.0)
        self.assertFalse(ok)
        self.assertEqual(why, "add_loss_guard")
        # 亏 4% (<5%) 不拦
        ok2, _ = self._allowed(add_loss_guard_enabled=True,
                               add_loss_guard_loss_pct=5.0,
                               last_price=9.6)
        self.assertTrue(ok2)
        # 只有 add 受影响：new 同条件放行
        ok3, _ = self._allowed(intent="new", add_loss_guard_enabled=True,
                               add_loss_guard_loss_pct=5.0)
        self.assertTrue(ok3)

    def test_missing_cost_or_ctx_switch_override(self):
        ok, _ = self._allowed(add_loss_guard_enabled=True,
                              add_loss_guard_loss_pct=5.0,
                              position_cost=None)
        self.assertTrue(ok)
        ok2, _ = self._allowed(add_loss_guard_enabled=False)
        self.assertTrue(ok2)
        # ctx 覆盖优先（ctx 值 None 才回落 baked）
        p = dict(self.p)
        c = dict(self.ctx)
        c["add_loss_guard_enabled"] = False
        ok3, _ = rs.side_buy_allowed(p, c, {"entry_style": "left"}, "add",
                                     1000, False, False, False, "10:00")
        self.assertTrue(ok3)

    def test_keys_declared(self):
        self.assertIn("add_loss_guard_enabled", rs.SIZING_PARAM_KEYS)
        self.assertIn("add_loss_guard_loss_pct", rs.SIZING_PARAM_KEYS)
        self.assertIn("position_cost", rs.SIZING_CTX_KEYS)
        self.assertIn("add_loss_guard_enabled", rs.SIZING_CTX_KEYS)


class _FakeCtx(object):
    def __init__(self, ticks):
        self._ticks = ticks

    def get_full_tick(self, symbols):
        return dict((s, dict(self._ticks.get(s, {}))) for s in symbols)

    def get_market_data_ex(self, *args, **kwargs):
        return {}

    def get_instrument_detail(self, code):
        return {"UpStopPrice": 12.0, "DownStopPrice": 8.0}


class B1PyramidTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_pyramid_20261218")
        cls.saved = dict(cls.mod.PARAMS)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        # 中文：构造金字塔加仓 run_round 夹具（stub 外部依赖与下单）。
        m = self.mod
        m.PARAMS.clear()
        m.PARAMS.update(self.saved)
        for key in ("sell_confirm_window_min",
                    "sell_confirm_window_min_stop_loss",
                    "sell_confirm_window_min_take_profit",
                    "sell_confirm_window_min_take_profit_clear",
                    "sell_confirm_window_cap_min",
                    "sell_confirm_close_reserve_min"):
            m.PARAMS.pop(key, None)
        # 2026-12-31 三腿全开后，本历史回放夹具显式钉住旧行为（与分钟窗摘除同口径）。
        for key in ("idle_exit_cfg", "vwap_fill_cfg", "signal_heat_cfg"):
            m.PARAMS[key] = dict((self.saved.get(key) or {}), enabled=False)
        m._STATE["signal_heat"] = {}
        m._STATE["idle_exit"] = {}
        m.PARAMS.update({
            "sell_confirm_rounds": 1, "sell_confirm_sec": 0,
            "sell_confirm_rebound_pct": 0,
            "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
            "non_trading_weekdays": [5, 6], "closed_days": [],
            "symbols": [SYM], "lot_size": 100, "emergency_stop": False,
            # 2026-12-29: bull 只剩线位移，合成买单改走受白名单管的移植腿。
            "rule_arm": {"fac_inst_sizing_probe": "live"},
            "_PORTED_RULES_FORCED_OFF": True,
            "t_enabled": False, "side_policy_enabled": False,
            "shadow": False, "sizing_enabled": True,
            "add_pyramid_enabled": True, "add_pyramid_arm_pct": 2.0,
            "add_pyramid_max_times": 1, "add_pyramid_size_pct": 30.0,
            "tp_plan": {DAY: {"600000": {"limit_pct": 9.9,
                                         "prev_close": 10.0}}},
        })
        self.placed = []
        self.ctx_calls = []
        self.now = MOMENT.timestamp()
        m._now_ts = lambda: self.now
        m._live_orders = lambda: ([], True)
        m._positions = lambda: {SYM: {"qty": 2000, "cost": 10.0,
                                      "can_use": 2000,
                                      "market_value": 21000.0}}
        m._cash = lambda: 100000.0
        m._account_total_asset = lambda: 200000.0
        m._deals = lambda: []
        m._probe_price_channels = lambda *a, **k: None
        m._subscribe_held = lambda *a, **k: None
        m._subscribe_1m_held = lambda *a, **k: None
        m._batch_ticks = lambda *a, **k: None
        m._flow_round_prepare = lambda *a, **k: None
        m._side_round_prepare = lambda *a, **k: None
        m._flow_readout = lambda *a, **k: None
        m._tp_readout = lambda *a, **k: None
        m._port_sell_readout = lambda *a, **k: None
        m._line_shift_readout = lambda *a, **k: None
        m._pump_legacy_downloads = lambda *a, **k: None
        m._reconcile_session_intents = lambda *a, **k: None
        m._open_buys_settle = lambda *a, **k: None
        m.cancel_leg = lambda *a, **k: []
        m._place = lambda ctx, signal: (self.placed.append(dict(signal)) or True, "ok")
        m.PARAMS["enabled_strategies"] = list(
            m.PARAMS.get("enabled_strategies") or []) + ["fac_inst_sizing_probe"]
        m._PORTED_RULES.clear()
        m._PORTED_RULES["fac_inst_sizing_probe"] = (
            lambda p, c: dict(self.buy_sig) if self.buy_sig else None,
            "fac_inst_sizing_probe")
        m.rule_take_profit = lambda p, c: None
        m.rule_take_profit_clear = lambda p, c: None
        m.rule_reduce_position = lambda p, c: None
        m.rule_stop_loss = lambda p, c: None
        m.rule_no_new_order_window = lambda p, c: (True, "")
        m.rule_ops_frequency_ok = lambda p, c: True
        m.rule_fillable = lambda p, c, side: (True, "")
        m.rule_cash_ok = lambda p, c, amt: True
        m.rule_amount_cap_ok = lambda p, amt: True
        m._buy_confirmed = lambda sym, ts: (True, "")
        # 中文：单调买确认默认开后，同一夹具仍需跳过确认窗以聚焦金字塔加仓。
        m._buy_confirm_record = lambda sym, ts: (True, "")
        m._buy_confirm_verdict = lambda sym, ts: (True, "")
        m._buy_retry_gate = lambda day, sym, price, orders=None: ""
        m._bucket_view = lambda *a, **k: {"industry_known": True,
                                          "cluster_set": True}
        if not hasattr(type(self), "_real_sizing_cap"):
            type(self)._real_sizing_cap = m.sizing_cap
        def _sizing_cap(ctx, positions, intent="new", pending_buys=None, kind=None):
            self.ctx_calls.append({"intent": intent,
                                   "pyramid": bool(ctx.get("_pyramid_add"))})
            return 50000.0, "", ""
        m.sizing_cap = _sizing_cap
        m._STATE.clear()
        m._STATE.update({
            "acct": "8001", "acct_ok": True, "acct_type": "", "ops": [],
            "cancel_tried": [], "warned": {}, "last_round": 0.0,
            "sent": set(), "buy_intents": {(DAY, SYM)},
            "buy_amounts": {}, "buy_seen": {}, "basis": {}, "basis_day": "",
            "sell_obs": {}, "sell_obs_day": "",
            "stop_fired": set(), "tp_fired": set(), "tp_stage_mem": {},
            "open_buys": {}, "open_buys_day": "",
            "buy_tries": {}, "buy_tries_day": "",
            "sell_obs_restore_day": "", "sell_obs_snap_body": "",
            "sell_obs_snap_at": 0.0,
        })
        self.buy_sig = {"kind": "pullback_buy", "side": "buy", "symbol": SYM,
                        "short_code": "BK600000", "qty": 1000, "price": 10.5,
                        "amount": 10500.0, "entry_style": "left",
                        "score": 0.8, "threshold": 0.5}

    def tearDown(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.saved)

    def test_helper_arms_only_with_profit_and_under_cap(self):
        c = {"position_qty": 2000, "position_cost": 10.0, "last_price": 10.5}
        self.assertTrue(self.mod._pyramid_add_ok(self.mod.PARAMS, c, DAY, SYM))
        self.assertFalse(self.mod._pyramid_add_ok(
            self.mod.PARAMS, dict(c, last_price=10.1), DAY, SYM))
        self.assertFalse(self.mod._pyramid_add_ok(
            self.mod.PARAMS, dict(c, position_cost=0.0), DAY, SYM))
        self.mod._STATE["pyramid_adds"] = {(DAY, SYM): 1}
        self.assertFalse(self.mod._pyramid_add_ok(self.mod.PARAMS, c, DAY, SYM))
        self.mod.PARAMS["add_pyramid_enabled"] = False
        self.mod._STATE["pyramid_adds"] = {}
        self.assertFalse(self.mod._pyramid_add_ok(self.mod.PARAMS, c, DAY, SYM))

    def test_run_round_exempts_same_symbol_day_and_counts_success(self):
        tick = {"lastPrice": 10.5, "lastClose": 10.0, "open": 10.2,
                "high": 10.6, "low": 10.1, "volume": 100000,
                "amount": 1.0e6, "askPrice": [10.51], "bidPrice": [10.49]}
        summary = self.mod.run_round(_FakeCtx({SYM: tick}), MOMENT)
        self.assertEqual(len(self.placed), 1, summary.get("skipped"))
        self.assertTrue(self.ctx_calls and self.ctx_calls[0]["pyramid"])
        self.assertEqual(self.mod._STATE["pyramid_adds"].get((DAY, SYM)), 1)
        reasons = [x["reason"] for x in summary["skipped"]]
        self.assertNotIn("same_symbol_day", reasons)

    def test_run_round_disabled_falls_back_to_same_symbol_day(self):
        self.mod.PARAMS["add_pyramid_enabled"] = False
        tick = {"lastPrice": 10.5, "lastClose": 10.0, "open": 10.2,
                "high": 10.6, "low": 10.1, "volume": 100000,
                "amount": 1.0e6, "askPrice": [10.51], "bidPrice": [10.49]}
        summary = self.mod.run_round(_FakeCtx({SYM: tick}), MOMENT)
        self.assertEqual(self.placed, [])
        reasons = [x["reason"] for x in summary["skipped"]]
        self.assertIn("same_symbol_day", reasons)
        self.assertFalse(self.mod._STATE.get("pyramid_adds"))

    def test_run_round_tp_and_stop_rebuy_blocks_still_bind(self):
        tick = {"lastPrice": 10.5, "lastClose": 10.0, "open": 10.2,
                "high": 10.6, "low": 10.1, "volume": 100000,
                "amount": 1.0e6, "askPrice": [10.51], "bidPrice": [10.49]}
        self.mod._STATE["stop_fired"].add((DAY, "600000"))
        summary = self.mod.run_round(_FakeCtx({SYM: tick}), MOMENT)
        self.assertEqual(self.placed, [])
        reasons = [x["reason"] for x in summary["skipped"]]
        self.assertIn("stop_loss_rebuy_block", reasons)

    def test_sizing_cap_applies_pyramid_size_cap_but_hard_caps_bind(self):
        # 中文：金字塔加仓金额上限取"持仓市值×比例"与所有硬帽的较小值。
        m = self.mod
        m.sizing_cap = type(self)._real_sizing_cap
        qty = {SYM: {"qty": 2000, "cost": 10.0, "market_value": 21000.0}}
        saved = {k: getattr(m, k) for k in
                 ("_sizing_view", "side_target_multiplier", "buy_size_caps",
                  "_flow_blend_for", "side_style_weight", "combine_side_weight")}
        try:
            m._sizing_view = lambda ctx, positions, pending=None: {"total_asset": 200000.0}
            m.side_target_multiplier = lambda p, s, intent: 1.0
            m.buy_size_caps = lambda p, s: {"per_trade": 100000.0}
            m._flow_blend_for = lambda *a: 1.0
            m.side_style_weight = lambda *a: 1.0
            m.combine_side_weight = lambda p, a, b: 1.0
            ctx = {"symbol": SYM, "position_qty": 2000, "position_cost": 10.0,
                   "last_price": 10.5, "_pyramid_add": True}
            amt, why, _note = m.sizing_cap(ctx, qty, "add")
            self.assertEqual(why, "")
            # 持仓市值 2000*10.5=21000 * 30% = 6300
            self.assertAlmostEqual(amt, 6300.0, places=2)
            # 硬帽更小时取硬帽
            m.buy_size_caps = lambda p, s: {"per_trade": 4000.0}
            amt2, why2, _ = m.sizing_cap(ctx, qty, "add")
            self.assertEqual(why2, "")
            self.assertAlmostEqual(amt2, 4000.0, places=2)
            # 尺寸缺失 fail-closed
            amt3, why3, _ = m.sizing_cap(dict(ctx, last_price=0.0), qty, "add")
            self.assertIsNone(amt3)
            self.assertEqual(why3, "pyramid_size_unavailable")
        finally:
            for k, v in saved.items():
                setattr(m, k, v)


if __name__ == "__main__":
    unittest.main()
