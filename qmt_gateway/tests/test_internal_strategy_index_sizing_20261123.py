# test_internal_strategy_index_sizing_20261123.py — 盒内指数涨跌 + 云端上限（2026-11-23）。
#
# 现场：盒上烘焙 market_state_enabled=False、emotion_enabled=True、
# missing_key_target_cap=0.5，而 index_change_pct 从来没有盒内读数 ⇒ 每一轮
# dims=['index_change'] ⇒ market_scale 恒 0.5000 ⇒ cash_probe room 只剩两千，
# 整天 hard_cap_below_floor，一笔新仓都开不出来。
#
# 改法两步（owner 2026-11-23 裁决）：
#   1. 指数日 K 盒内自算 index_change_pct（同源两根收盘价，不乘 100）；
#   2. 云端 market_scale 当上限再打 0.9 折扣（今日 0.7946×0.9=0.7152），
#      外脑读数缺失/过期 ⇒ 退回盲区帽 0.5（断更只会更保守）。
# 反转的边界：只有 index_change 例外；breadth / macro / state 继续弃权。
#
# English: locks for the in-box index change reading and the cloud-derived ceiling.
import importlib.util
import os
import sys
import tempfile
import unittest
from datetime import datetime

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, GW_DIR)
sys.path.insert(0, os.path.dirname(GW_DIR))

import rules_sizing  # noqa: E402

_MOMENT = datetime(2026, 11, 23, 10, 30)
_TODAY = "20261123"


def build_sandbox(out_dir):
    import subprocess
    builder = os.path.join(os.path.dirname(GW_DIR), "scripts", "build_local_executor.py")
    proc = subprocess.run([sys.executable, builder, "--target", "sandbox",
                           "--out-dir", out_dir], capture_output=True, text=True,
                          cwd=os.path.dirname(GW_DIR))
    path = ""
    for token in proc.stdout.replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    return proc.returncode, proc.stdout + proc.stderr, path


def load_module(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class _Entry(object):
    def __init__(self, closes, times):
        self.close = closes
        self.volume = [1 for _ in closes]
        self.amount = [1 for _ in closes]
        self._times = times

    @property
    def index(self):
        return self._times


class _FakeContext(object):
    def __init__(self, bars):
        self._bars = bars

    def get_market_data_ex(self, *args, **kwargs):
        return self._bars


class IndexSizingTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = build_sandbox(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = load_module(path, "sandbox_index_sizing_under_test")

    def setUp(self):
        self.mod._STATE.update({"index_change_state": {}, "warned": {}})
        self.saved = dict(self.mod.PARAMS)

    def tearDown(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.saved)

    def _ctx(self, closes, times):
        code = "000001.SH"
        return _FakeContext({code: _Entry(closes, times)})

    def test_two_bars_give_todays_change(self):
        ctx = self._ctx([10.0, 10.185], ["202611201500", "202611231030"])
        self.assertAlmostEqual(self.mod._index_change_pct(ctx, _MOMENT), 1.85, places=4)

    def test_last_bar_not_today_abstains(self):
        ctx = self._ctx([10.0, 10.185], ["2026111901500", "202611201500"])
        self.assertIsNone(self.mod._index_change_pct(ctx, _MOMENT),
                          "拿昨天的涨跌冒充今天")

    def test_single_bar_abstains(self):
        ctx = self._ctx([10.0], ["202611231030"])
        self.assertIsNone(self.mod._index_change_pct(ctx, _MOMENT))

    def test_no_bars_abstains(self):
        self.assertIsNone(self.mod._index_change_pct(_FakeContext({}), _MOMENT))

    def test_missing_index_key_keeps_the_blind_spot_cap(self):
        ctx = {"emotion_phase": "ferment"}
        scale, dims = rules_sizing.market_scale(self.mod.PARAMS, ctx)
        self.assertAlmostEqual(scale, 0.5, places=6)
        self.assertIn("index_change", dims)

    def test_real_index_reading_raises_the_scale(self):
        ctx = {"emotion_phase": "ferment", "index_change_pct": -1.085}
        scale, dims = rules_sizing.market_scale(self.mod.PARAMS, ctx)
        self.assertAlmostEqual(scale, 0.8955515053110695, places=6)
        self.assertEqual(dims, [])

    def test_cloud_ceiling_clamps_to_the_conservative_tier(self):
        ceiling = 0.7945711681887514 * 0.9
        ctx = {"emotion_phase": "ferment", "index_change_pct": -1.085,
               "market_scale_ceiling": ceiling}
        scale, _dims = rules_sizing.market_scale(self.mod.PARAMS, ctx)
        self.assertAlmostEqual(scale, ceiling, places=9)

    def test_ceiling_helper_uses_cloud_scale_times_margin(self):
        self.mod.PARAMS["t_macro"] = {"market_scale": 0.7945711681887514,
                                      "asof_age_sec": 60}
        self.assertAlmostEqual(self.mod._market_scale_ceiling(),
                               0.7945711681887514 * 0.9, places=9)

    def test_stale_cloud_snapshot_falls_back_to_blind_cap(self):
        self.mod.PARAMS["t_macro"] = {"market_scale": 0.7945711681887514,
                                      "asof_age_sec": 10 ** 6}
        self.assertAlmostEqual(self.mod._market_scale_ceiling(), 0.5)

    def test_missing_cloud_snapshot_falls_back_to_blind_cap(self):
        self.mod.PARAMS.pop("t_macro", None)
        self.assertAlmostEqual(self.mod._market_scale_ceiling(), 0.5)

    def test_missing_margin_never_gives_an_unbounded_ceiling(self):
        self.mod.PARAMS["t_macro"] = {"market_scale": 0.7945711681887514,
                                      "asof_age_sec": 60}
        self.mod.PARAMS.pop("market_scale_ceiling_margin", None)
        self.assertAlmostEqual(self.mod._market_scale_ceiling(), 0.5)
        self.assertTrue(self.mod._STATE["warned"].get("ms_ceiling_cfg"))

    def test_only_the_index_dimension_was_reversed(self):
        """11-17 纪律：breadth / macro / market_state 仍缺席，不许喂默认值。"""
        text = open(os.path.join(GW_DIR, "qmt_internal_strategy.py"),
                    encoding="utf-8").read()
        start = text.index("def _sizing_view(")
        end = text.index("def ", start + 10)
        body = text[start:end]
        for key in ('out["breadth_up_ratio"]', 'out["macro_events"]',
                    'out["market_state"]', 'out["risk_tier"]'):
            self.assertNotIn(key, body, "给弃权维度喂了值：%s" % key)
        self.assertIn('out["market_scale_ceiling"]', body)


    # ------------------------------------------------------------------
    # MARKET-SCALE-ACCOUNT-CAP 2026-12-23: 盒端独立账户 cap / 三读数
    # ------------------------------------------------------------------
    def _today(self):
        return self.mod.day_key(self.mod.now_cn())

    # 构造一份合法的盒端 account_risk 白名单文档，供本组用例覆盖/覆写字段。
    def _risk_doc(self, **overrides):
        doc = {
            "schema_version": 1,
            "user_id": "u_box",
            "day": self._today(),
            "generated_at": "2026-12-23T10:00:00+08:00",
            "asof": "2026-12-23T10:00:00+08:00",
            "asof_age_sec": 30.0,
            "equity": 100000.0,
            "equity_drawdown": 0.20,
            "window_stop_losses": 1,
            "stop_loss_offset_pct": 3.0,
            "base_stop_loss_pct": 6.0,
            "ok": True,
            "reason": "",
        }
        doc.update(overrides)
        return doc

    def test_account_risk_is_injected_into_sizing_view_and_computes_account_scale(self):
        self.mod.PARAMS["account_risk"] = self._risk_doc()
        self.mod.PARAMS["account_uid"] = "u_box"
        view = self.mod._sizing_view({}, {}, [])
        self.assertEqual(view["equity_drawdown"], 0.20)
        self.assertEqual(view["window_stop_losses"], 1.0)
        self.assertEqual(view["stop_loss_offset_pct"], 3.0)
        self.assertEqual(view["base_stop_loss_pct"], 6.0)
        self.assertEqual(view["equity"], 100000.0)
        self.assertIn("market_scale_ceiling", view)
        self.assertAlmostEqual(
            rules_sizing.account_scale(self.mod.PARAMS, view), 0.5, places=9)
        # account_scale 只是诊断：不改变 target / 有效 market_scale
        view["total_asset"] = 100000.0
        with_risk = rules_sizing.target_position(self.mod.PARAMS, dict(view))
        self.mod.PARAMS.pop("account_risk", None)
        view2 = self.mod._sizing_view({}, {}, [])
        view2["total_asset"] = 100000.0
        without_risk = rules_sizing.target_position(self.mod.PARAMS, dict(view2))
        self.assertIsNone(rules_sizing.account_scale(self.mod.PARAMS, view2))
        self.assertAlmostEqual(with_risk["market_scale"], without_risk["market_scale"])
        self.assertAlmostEqual(with_risk["target"], without_risk["target"])
        self.assertAlmostEqual(with_risk["room"], without_risk["room"])

    def test_missing_or_invalid_account_risk_abstains_without_zero_fill(self):
        # 缺键：不注入任何账户键，account_scale 弃权，ceiling 仍在
        self.mod.PARAMS.pop("account_risk", None)
        view = self.mod._sizing_view({}, {}, [])
        for key in ("equity_drawdown", "window_stop_losses",
                    "stop_loss_offset_pct", "base_stop_loss_pct", "equity"):
            self.assertNotIn(key, view)
        self.assertIsNone(rules_sizing.account_scale(self.mod.PARAMS, view))
        self.assertIn("market_scale_ceiling", view)
        # 部分键缺失：只注入存在的合法键，缺键不写 0
        doc = self._risk_doc()
        doc.pop("stop_loss_offset_pct")
        doc.pop("base_stop_loss_pct")
        self.mod.PARAMS["account_risk"] = doc
        view2 = self.mod._sizing_view({}, {}, [])
        self.assertEqual(view2["equity_drawdown"], 0.20)
        self.assertNotIn("stop_loss_offset_pct", view2)
        self.assertNotIn("base_stop_loss_pct", view2)
        # 非法数值（负/NaN/bool）被跳过，不注入 0
        self.mod.PARAMS["account_risk"] = self._risk_doc(
            equity_drawdown=-0.1, window_stop_losses=True,
            stop_loss_offset_pct=float("nan"))
        view3 = self.mod._sizing_view({}, {}, [])
        self.assertNotIn("equity_drawdown", view3)
        self.assertNotIn("window_stop_losses", view3)
        self.assertNotIn("stop_loss_offset_pct", view3)

    # 跨日/过期/串号/ok=false/未知字段都必须整份弃权，不注入任何账户键。
    def test_account_risk_rejects_cross_day_stale_uid_and_unknown_fields(self):
        self.mod.PARAMS["account_uid"] = "u_box"
        cases = [
            self._risk_doc(day="1999-01-01"),
            self._risk_doc(asof_age_sec=10 ** 6),
            self._risk_doc(user_id="u_other"),
            self._risk_doc(ok=False),
            dict(self._risk_doc(), extra_field=1),
        ]
        for doc in cases:
            self.mod.PARAMS["account_risk"] = doc
            self.assertEqual(self.mod._account_risk_ctx(), {}, doc)
            view = self.mod._sizing_view({}, {}, [])
            self.assertNotIn("equity_drawdown", view)
            self.assertIsNone(rules_sizing.account_scale(self.mod.PARAMS, view))

    def test_market_scale_ceiling_still_reads_effective_market_scale(self):
        self.mod.PARAMS["t_macro"] = {"market_scale": 0.80, "market_factor": 0.30,
                                      "asof_age_sec": 60}
        self.assertAlmostEqual(self.mod._market_scale_ceiling(), 0.80 * 0.9, places=9)

    def test_run_t_prefers_market_factor_and_falls_back_with_trace(self):
        self.assertEqual(self.mod._t_macro_market_factor(
            {"market_factor": 0.7, "market_scale": 0.2}), 0.7)
        self.mod._STATE["warned"] = {}
        self.assertEqual(self.mod._t_macro_market_factor(
            {"market_scale": 0.2}), 0.2)
        self.assertTrue(self.mod._STATE["warned"].get("t_market_factor_fallback"))
        self.assertIsNone(self.mod._t_macro_market_factor({}))

    def test_run_t_base_ctx_carries_market_factor(self):
        import contextlib
        import io
        mod = self.mod
        saved = dict(mod.PARAMS)
        saved_fns = {}
        names = ("_run_t_prepare", "_tick_of", "_t_base_ctx_inputs",
                 "_t_effective_spread", "_strategic_busy_for",
                 "_t_opposite_leg_blocked", "_round_signal_of",
                 "_strategic_room_of", "_float_mcap_yi_of", "t_round_state",
                 "_log_t_cost", "_log")
        for name in names:
            saved_fns[name] = getattr(mod, name)
        captured = []

        class _Book(object):
            rounds = {}

            def open_for(self, symbol, day):
                return False

            def context_for(self, ctx, symbol):
                return ctx

        # 构造 _run_t_prepare 返回值，让 _run_t 把 market_factor 透传进 base ctx。
        prep = {
            "macro": {"market_factor": 0.7, "market_scale": 0.2,
                      "index_change_pct": 0.5, "market_state": "range",
                      "market_state_age_sec": 60.0},
            "stale_sec": 900.0,
            "pos_view": {"600000.SH": {"qty": 1000}},
            "now_ts": 1000.0,
            "hhmm": "10:30",
            "holdings_value": 10000.0,
            "holdings_src": "counter",
            "book": _Book(),
            "rebuilt": [],
            "unknown": [],
            "pending_rows": [],
            "listed_cov": 100.0,
            "stop_pct": 8.0,
        }
        try:
            mod.PARAMS["t_enabled"] = True
            mod.PARAMS["t_signal_codes"] = {"t_buy_first": "TB"}
            mod._run_t_prepare = lambda *a, **k: ("ok", prep)
            mod._tick_of = lambda ctx, sym: {"last_price": 10.0, "prev_close": 10.0,
                                             "high": 10.2, "low": 9.9,
                                             "volume": 1000.0, "amount": 10000.0}
            mod._t_base_ctx_inputs = lambda *a, **k: {
                "plan_now": None, "pre_row": None, "spread_ctx": {},
                "vwap_value": 10.0, "turnover_pct": 1.0, "no_precalc": False,
                "vol_ratio": 1.0}
            mod._t_effective_spread = lambda *a, **k: 2.0
            mod._strategic_busy_for = lambda *a, **k: False
            mod._t_opposite_leg_blocked = lambda *a, **k: False
            mod._round_signal_of = lambda *a, **k: ""
            mod._strategic_room_of = lambda *a, **k: 0.0
            mod._float_mcap_yi_of = lambda *a, **k: None
            mod._log_t_cost = lambda *a, **k: None
            mod._log = lambda *a, **k: None

            def _state(params, ctx, rnd):
                captured.append(dict(ctx))
                return {"action": "hold", "reason": "test"}

            mod.t_round_state = _state
            with contextlib.redirect_stdout(io.StringIO()):
                mod._run_t(object(), _MOMENT, [], {"600000.SH": {"qty": 1000}},
                           [], 100000.0, 100000.0, _TODAY, {})
        finally:
            for name, fn in saved_fns.items():
                setattr(mod, name, fn)
            mod.PARAMS.clear()
            mod.PARAMS.update(saved)
        self.assertTrue(captured)
        self.assertEqual(captured[0]["market_factor"], 0.7)
        self.assertEqual(captured[0]["market_scale"], 0.2)


if __name__ == "__main__":
    unittest.main()
