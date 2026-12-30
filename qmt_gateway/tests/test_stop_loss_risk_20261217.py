# test_stop_loss_risk_20261217.py — §STOP-LOSS-RISK-ADAPTIVE 行为锁（2026-12-17）。
#
# 覆盖：旧 -7%/-4% 档位、ATR 自适应缓冲只放宽、cap 夹取与单调、压力否决、
# bear 位移优先、早盘 probe guard、下探回升抑制、收复线价、回补闸与时段边界。
# 规则层直接导入 local_executor；策略层直接导入 qmt_internal_strategy 并注入 PARAMS/_STATE。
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

import local_executor as lex  # noqa: E402
import qmt_internal_strategy as strat  # noqa: E402

DAY = "20261217"
SYM = "600000.SH"
CN = timezone(timedelta(hours=8))
MOMENT = datetime(2026, 12, 17, 10, 30, 0, tzinfo=CN)


def _bars(close=10.0, high=10.2, low=9.8, n=6):
    return [{"high": high, "low": low, "close": close} for _ in range(n)]


def ctx(**overrides):
    base = {
        "symbol": "600000.SH", "day": DAY, "weekday": 4, "closed_days": [],
        "hhmm": "10:30", "trading_day": True,
        "last_price": 10.0, "prev_close": 10.0, "volume_ratio": 1.0,
        "position_qty": 1000, "position_cost": 10.0,
    }
    base.update(overrides)
    return base


def healthy(**overrides):
    """ATR 4% + two known non-stress families => buffer is allowed."""
    base = dict(bars_closed=_bars(), last_price=9.2, prev_close=10.0,
                volume_ratio=1.0, flow_today_pct=0.0)
    base.update(overrides)
    return ctx(**base)


class StopLossLinesTest(unittest.TestCase):
    def setUp(self):
        self.p = dict(lex.PARAMS)

    def test_old_band_without_any_health_fields(self):
        c = ctx(last_price=9.30)
        lines = lex._stop_loss_lines(self.p, c)
        base = lex._shifted_lines(self.p, c)
        self.assertAlmostEqual(lines["sl_ratio"], base["sl_ratio"])
        self.assertAlmostEqual(lines["reduce_ratio"], base["reduce_ratio"])
        self.assertEqual(lines["buffer_pp"], 0)
        self.assertFalse(lines["stress"])
        self.assertIsNotNone(lex.rule_stop_loss(self.p, ctx(last_price=9.30)))
        self.assertIsNone(lex.rule_stop_loss(self.p, ctx(last_price=9.31)))
        self.assertIsNotNone(lex.rule_reduce_position(self.p, ctx(last_price=9.60)))

    def test_atr_buffer_only_widens(self):
        c = healthy(last_price=9.20)
        lines = lex._stop_loss_lines(self.p, c)
        self.assertAlmostEqual(lines["buffer_pp"], 1.5)
        self.assertAlmostEqual(lines["sl_ratio"], 0.915)
        self.assertAlmostEqual(lines["reduce_ratio"], 0.945)
        # clear line (-8.5%) stays strictly deeper than the trim line (-5.5%);
        # widening only lowers the ratio (never tightens past the old band).
        self.assertGreater(lines["reduce_ratio"], lines["sl_ratio"])
        self.assertLessEqual(lines["sl_ratio"], self.p["stop_loss_ratio"])
        self.assertLessEqual(lines["reduce_ratio"], self.p["reduce_position_ratio"])
        # -8% is inside the widened -8.5% clear line; -8.6% clears it.
        self.assertIsNone(lex.rule_stop_loss(self.p, healthy(last_price=9.20)))
        self.assertIsNotNone(lex.rule_stop_loss(self.p, healthy(last_price=9.14)))
        # -5% is inside -5.5%; -5.6% trims.
        self.assertIsNone(lex.rule_reduce_position(self.p, healthy(last_price=9.50)))
        self.assertIsNotNone(lex.rule_reduce_position(self.p, healthy(last_price=9.44)))

    def test_cap_and_zero_switches(self):
        huge = healthy(bars_closed=_bars(close=10.0, high=11.0, low=9.0))
        lines = lex._stop_loss_lines(self.p, huge)
        self.assertAlmostEqual(lines["buffer_pp"], 1.5,
                               msg="cap_pp must clamp a 20% ATR")
        self.assertAlmostEqual(lines["sl_ratio"], 0.915)
        # atr_bars=0 falls back to day range: (10.5-9.5)/10 = 10%.
        day_range = healthy(bars_closed=[], day_high=10.5, day_low=9.5,
                            prev_close=10.0)
        self.assertAlmostEqual(lex._stop_loss_lines(self.p, day_range)["buffer_pp"], 1.5)
        off = dict(self.p, stop_loss_adaptive_atr_mult=0)
        self.assertEqual(lex._stop_loss_lines(off, healthy())["buffer_pp"], 0)
        # 负倍率同样视为关缓冲（不得反向收窄）。
        off = dict(self.p, stop_loss_adaptive_atr_mult=-0.5)
        self.assertEqual(lex._stop_loss_lines(off, healthy())["buffer_pp"], 0)
        off = dict(self.p, stop_loss_adaptive_cap_pp=0)
        self.assertEqual(lex._stop_loss_lines(off, healthy())["buffer_pp"], 0)
        # 显式 atr_bars=0 必须跳过日线 ATR 改走日内振幅：窄日线（1%）只给 0.5pp，
        # 宽日内（10%）给满 1.5pp，证明分支真的切换了。
        narrow = healthy(bars_closed=_bars(close=10.0, high=10.05, low=9.95),
                         day_high=10.5, day_low=9.5, prev_close=10.0)
        self.assertAlmostEqual(
            lex._stop_loss_lines(self.p, narrow)["buffer_pp"], 0.5)
        p0 = dict(self.p, stop_loss_adaptive_atr_bars=0)
        self.assertAlmostEqual(
            lex._stop_loss_lines(p0, narrow)["buffer_pp"], 1.5)

    def test_stress_veto_and_missing_health(self):
        stressed = healthy(last_price=9.14, volume_ratio=2.4,
                           flow_today_pct=-1.2)
        lines = lex._stop_loss_lines(self.p, stressed)
        self.assertTrue(lines["stress"])
        self.assertEqual(lines["buffer_pp"], 0)
        self.assertAlmostEqual(lines["sl_ratio"], self.p["stop_loss_ratio"])
        # Missing health data => known < quorum => old band, no probe suppression.
        missing = ctx(last_price=9.14, bars_closed=_bars())
        lines = lex._stop_loss_lines(self.p, missing)
        self.assertEqual(lines["buffer_pp"], 0)
        self.assertFalse(lines["stress"])
        self.assertFalse(lex._stop_probe_guard(self.p, missing, lines, 10.0, 9.14))
        # Master switch off => old band even with perfect health.
        off = dict(self.p, stop_loss_adaptive_enabled=False)
        lines = lex._stop_loss_lines(off, healthy(last_price=9.14))
        self.assertEqual(lines["buffer_pp"], 0)
        self.assertFalse(lex._stop_probe_guard(off, healthy(last_price=9.14),
                                               lines, 10.0, 9.14))

    def test_bear_shift_wins(self):
        c = healthy(last_price=9.40, _sell_bear_hit=True)
        lines = lex._stop_loss_lines(self.p, c)
        base = lex._shifted_lines(self.p, c)
        self.assertAlmostEqual(lines["sl_ratio"], base["sl_ratio"])
        self.assertAlmostEqual(lines["reduce_ratio"], base["reduce_ratio"])
        self.assertEqual(lines["buffer_pp"], 0)
        self.assertFalse(lex._stop_probe_guard(self.p, c, lines, 10.0, 9.40))


class ProbeGuardTest(unittest.TestCase):
    def setUp(self):
        self.p = dict(lex.PARAMS)

    def test_early_window_suppresses_only_near_the_line(self):
        # Rollback tier: explicit monotonic off keeps the legacy None return.
        off = dict(self.p, sell_confirm_monotonic_enabled=False)
        c = healthy(hhmm="09:33", last_price=9.14, day_low=None)
        hit = lex.rule_stop_loss(off, c)
        self.assertIsNone(hit)
        self.assertEqual(c.get("_stop_guard_reason"), "stop_loss_probe")
        self.assertNotIn("_tp_line_price", c)
        # Monotonic tier: near-the-line probe guard keeps the hit (window starts
        # instead of skipping the round) and records the reason.
        on = dict(self.p, sell_confirm_monotonic_enabled=True,
                  protective_waterline_enabled=False)
        c_on = healthy(hhmm="09:33", last_price=9.14, day_low=None)
        self.assertIsNotNone(lex.rule_stop_loss(on, c_on))
        self.assertEqual(c_on.get("_stop_guard_reason"), "stop_loss_probe")
        # Hard crash beyond line - extra 1.0pp releases the clear.
        self.assertIsNotNone(lex.rule_stop_loss(
            off, healthy(hhmm="09:33", last_price=9.04, day_low=None)))
        # After the window the same -8.6% clears.
        self.assertIsNotNone(lex.rule_stop_loss(
            off, healthy(hhmm="09:46", last_price=9.14, day_low=None)))
        # Missing health quorum never suppresses.
        self.assertIsNotNone(lex.rule_stop_loss(
            off, ctx(hhmm="09:33", last_price=9.14, bars_closed=_bars())))

    def test_rebound_off_low_suppresses(self):
        off = dict(self.p, sell_confirm_monotonic_enabled=False)
        c = healthy(hhmm="10:30", last_price=9.10, day_low=9.00)
        self.assertIsNone(lex.rule_stop_loss(off, c))
        self.assertEqual(c.get("_stop_guard_reason"), "stop_loss_probe")
        # Monotonic tier: probe guard no longer skips the stop-loss hit.
        on = dict(self.p, sell_confirm_monotonic_enabled=True,
                  protective_waterline_enabled=False)
        c_on = healthy(hhmm="10:30", last_price=9.10, day_low=9.00)
        self.assertIsNotNone(lex.rule_stop_loss(on, c_on))
        self.assertEqual(c_on.get("_stop_guard_reason"), "stop_loss_probe")
        off_reb = dict(off, stop_loss_probe_rebound_pct=0)
        self.assertIsNotNone(lex.rule_stop_loss(off_reb, healthy(
            hhmm="10:30", last_price=9.10, day_low=9.00)))
        # Stress confirmed => the rebound must not wash a real breakdown.
        stressed = healthy(hhmm="10:30", last_price=9.10, day_low=9.00,
                           volume_ratio=2.4, flow_today_pct=-1.2)
        self.assertIsNotNone(lex.rule_stop_loss(off, stressed))
        # Missing day_low never suppresses (fail-closed old behaviour).
        self.assertIsNotNone(lex.rule_stop_loss(off, healthy(
            hhmm="10:30", last_price=9.10, day_low=None)))

    def test_line_price_is_the_criterion_not_the_quote(self):
        c = healthy(hhmm="10:30", last_price=9.14)
        hit = lex.rule_stop_loss(self.p, c)
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(c["_tp_line_price"], 9.15, places=3)


class StopRebuyBlockTest(unittest.TestCase):
    def setUp(self):
        self._old_params = strat.PARAMS
        self._old_state = dict(strat._STATE)
        strat.PARAMS = {
            "signal_codes": {"stop_loss": "SL", "reduce_position": "RD"},
            "stop_loss_rebuy_block": True,
            "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
            "non_trading_weekdays": [5, 6],
            "closed_days": [],
        }
        strat._STATE["stop_fired"] = set()

    def tearDown(self):
        strat.PARAMS = self._old_params
        strat._STATE.clear()
        strat._STATE.update(self._old_state)

    def test_note_only_for_sl_rd(self):
        strat._stop_note_placed(DAY, "600000.SH", "SL600000")
        self.assertTrue(strat._stop_fired(DAY, "600000.SH", []))
        strat._STATE["stop_fired"] = set()
        strat._stop_note_placed(DAY, "600000.SH", "TP600000")
        self.assertFalse(strat._stop_fired(DAY, "600000.SH", []))
        strat._stop_note_placed(DAY, "600000.SH", "TPR600000")
        self.assertFalse(strat._stop_fired(DAY, "600000.SH", []))

    def test_counter_order_rows_also_count(self):
        orders = [{"symbol": "600000.SH", "short_code": "RD600000"}]
        self.assertTrue(strat._stop_fired(DAY, "600000.SH", orders))
        self.assertFalse(strat._stop_fired(DAY, "600001.SH", orders))
        self.assertFalse(strat._stop_fired("20261218", "600000.SH", []))

    def test_stop_fired_day_key_auto_expires(self):
        # 当日触发记忆按 (day, symbol) 落键：次日自然失效，不需要手工清理。
        strat._stop_note_placed(DAY, "600000.SH", "SL600000")
        self.assertTrue(strat._stop_fired(DAY, "600000.SH", []))
        self.assertFalse(strat._stop_fired("20261218", "600000.SH", []))
        strat._stop_note_placed("20261218", "600000.SH", "SL600000")
        self.assertTrue(strat._stop_fired("20261218", "600000.SH", []))
        # 其他代码仍不受影响。
        self.assertFalse(strat._stop_fired(DAY, "600001.SH", []))

    def test_session_boundary_1452(self):
        # 固定 UTC+8 构造时刻，不依赖宿主机时区（CI 常为 UTC）。
        def ts(h, m, s):
            return datetime(2026, 12, 17, h, m, s, tzinfo=CN).timestamp()
        # 14:51:59 is still inside the afternoon window (59s left);
        # 14:52:01 is outside both cash sessions.
        self.assertEqual(strat._sell_window_remaining_sec(ts(14, 51, 59)), 1)
        self.assertIsNone(strat._sell_window_remaining_sec(ts(14, 52, 1)))
        self.assertIsNone(strat._sell_window_remaining_sec(ts(15, 0, 0)))
        self.assertEqual(strat._sell_window_remaining_sec(ts(9, 30, 0)),
                         7200)
        self.assertIsNone(strat._sell_window_remaining_sec(ts(11, 30, 0)))
        self.assertEqual(strat._sell_window_remaining_sec(ts(11, 0, 0)), 1800)
        self.assertEqual(strat._sell_window_remaining_sec(ts(13, 0, 0)),
                         6720)


if __name__ == "__main__":
    unittest.main()


class SellChainInvariantsTest(unittest.TestCase):
    """§360 对既有 T+1/板价/时段边界的非侵入锁（纯函数层）。"""

    def setUp(self):
        self._old_params = strat.PARAMS
        self._old_state = dict(strat._STATE)

    def tearDown(self):
        strat.PARAMS = self._old_params
        strat._STATE.clear()
        strat._STATE.update(self._old_state)

    def test_reduce_position_uses_can_use_qty(self):
        # 减仓量取 min(持仓, 可卖) 后按整手向下取整；未知 can_use 仍回退持仓量。
        p = dict(lex.PARAMS)
        hit = lex.rule_reduce_position(p, ctx(
            last_price=9.50, position_qty=1000, can_use_qty=300))
        self.assertIsNotNone(hit)
        self.assertEqual(hit["qty"], 100)
        hit = lex.rule_reduce_position(p, ctx(
            last_price=9.50, position_qty=1000, can_use_qty=None))
        self.assertIsNotNone(hit)
        self.assertEqual(hit["qty"], 500)

    def test_clamp_sell_price_board_band(self):
        class _Ctx(object):
            def __init__(self, detail=None):
                self._detail = detail

            def get_instrument_detail(self, code):
                if self._detail is None:
                    raise RuntimeError("no instrument")
                return dict(self._detail)

        strat.PARAMS = {"tp_plan": {DAY: {"600000": {
            "limit_pct": 9.9, "prev_close": 10.0}}}}
        c = {"day": DAY, "prev_close": 10.0}
        # 盒内权威跌停价优先：低于跌停的卖限价被夹回 9.00，不落板外。
        got, src = strat._clamp_sell_price(
            _Ctx({"UpStopPrice": 11.0, "DownStopPrice": 9.0}), SYM, 8.5, c)
        self.assertEqual((got, src), (9.0, "instrument"))
        got, src = strat._clamp_sell_price(
            _Ctx({"UpStopPrice": 11.0, "DownStopPrice": 9.0}), SYM, 12.0, c)
        self.assertEqual((got, src), (11.0, "instrument"))
        # 没有 instrument 时用 tick.prev_close × 烘入板宽夹到 9.01。
        got, src = strat._clamp_sell_price(_Ctx(), SYM, 8.5, c)
        self.assertEqual((got, src), (9.01, "tick_prev"))
        # 板宽完全不可知 -> fail-closed 返回 (None, "none")。
        strat.PARAMS = {"tp_plan": None}
        got, src = strat._clamp_sell_price(_Ctx(), SYM, 8.5, c)
        self.assertEqual((got, src), (None, "none"))

    def test_trade_session_ok_boundaries(self):
        # 源模板不含共享工具层（构建时注入沙箱产物）；这里临时挂上规则层同源
        # 的 day_key/hhmm_now/rule_is_trading_day/rule_window_hit 以测真实闸门。
        for name in ("day_key", "hhmm_now", "rule_is_trading_day", "rule_window_hit"):
            if not hasattr(strat, name):
                setattr(strat, name, getattr(lex, name))
                self.addCleanup(lambda n=name: delattr(strat, n))
        strat.PARAMS = {
            "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
            "non_trading_weekdays": [5, 6],
            "closed_days": [],
        }

        def at(h, m, s):
            return datetime(2026, 12, 17, h, m, s, tzinfo=CN)

        self.assertEqual(strat._trade_session_ok(at(14, 51, 59)), (True, "ok"))
        self.assertEqual(strat._trade_session_ok(at(14, 52, 0)),
                         (False, "outside_trading_session"))
        self.assertEqual(strat._trade_session_ok(at(14, 52, 1)),
                         (False, "outside_trading_session"))
        self.assertEqual(strat._trade_session_ok(at(14, 57, 0)),
                         (False, "outside_trading_session"))
        self.assertEqual(strat._trade_session_ok(at(15, 0, 0)),
                         (False, "outside_trading_session"))
        self.assertEqual(strat._trade_session_ok(at(9, 30, 0)), (True, "ok"))
        self.assertEqual(strat._trade_session_ok(at(11, 30, 0)),
                         (False, "outside_trading_session"))

    def test_rule_window_hit_half_open(self):
        w = [["09:30", "11:30"], ["13:00", "14:52"]]
        self.assertTrue(lex.rule_window_hit(lex.PARAMS, w, "09:30"))
        self.assertFalse(lex.rule_window_hit(lex.PARAMS, w, "11:30"))
        self.assertTrue(lex.rule_window_hit(lex.PARAMS, w, "14:51"))
        self.assertFalse(lex.rule_window_hit(lex.PARAMS, w, "14:52"))
        self.assertFalse(lex.rule_window_hit(lex.PARAMS, w, "15:00"))


def _build_sandbox(out_dir):
    proc = subprocess.run([sys.executable, BUILDER, "--target", "sandbox",
                           "--out-dir", out_dir],
                          capture_output=True, text=True, cwd=REPO)
    path = ""
    for token in (proc.stdout + proc.stderr).replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    return proc.returncode, proc.stdout + proc.stderr, path


class _FakeCtx(object):
    """run_round 最小 ContextInfo 替身：tick + 可选 instrument 板价。"""

    def __init__(self, ticks, detail=None):
        self._ticks = ticks
        self._detail = detail

    def get_full_tick(self, symbols):
        return dict((s, dict(self._ticks.get(s, {}))) for s in symbols)

    def get_market_data_ex(self, *args, **kwargs):
        return {}

    def get_instrument_detail(self, code):
        if self._detail is None:
            raise RuntimeError("no instrument")
        return dict(self._detail)


class StopRebuyRunRoundTest(unittest.TestCase):
    """§360 回补闸 / T+1 / 板价夹取 / 14:52 边界的 run_round 行为锁。"""

    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build_sandbox(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        spec = importlib.util.spec_from_file_location("sandbox_stop_loss_round", path)
        cls.mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.mod)
        cls.saved_params = dict(cls.mod.PARAMS)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        # run_round 夹具：外部行情/持仓/规则函数全部打桩，只验证回补闸
        # 顺序、卖链 T+1 截量与板价夹取、以及 14:52 时段边界。
        m = self.mod
        m.PARAMS.clear()
        m.PARAMS.update(self.saved_params)
        m.PARAMS.update({
            "signal_codes": {"stop_loss": "SL", "reduce_position": "RD",
                             "take_profit": "TP", "take_profit_clear": "TT"},
            "stop_loss_rebuy_block": True,
            "tp_rebuy_block": True,
            "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
            "non_trading_weekdays": [5, 6],
            "closed_days": [],
            "symbols": [SYM],
            "hot_pool": {},
            "lot_size": 100,
            "emergency_stop": False,
            "rule_arm": {"fac_stop_rebuy_probe": "live"},
            "_PORTED_RULES_FORCED_OFF": True,
            "t_enabled": False,
            "side_policy_enabled": False,
            "tp_plan": {DAY: {"600000": {"limit_pct": 9.9, "prev_close": 10.0}}},
        })
        # 观察窗派生的计数/分钟键在本组只测闸门顺序与卖链裁剪，统一走
        # "单轮即出"的 legacy 路径，避免首轮 pending 掩盖真正的判定原因。
        for key in ("sell_confirm_window_min",
                    "sell_confirm_window_min_stop_loss",
                    "sell_confirm_window_min_take_profit",
                    "sell_confirm_window_min_take_profit_clear",
                    "sell_confirm_window_cap_min",
                    "sell_confirm_close_reserve_min"):
            m.PARAMS.pop(key, None)
        m.PARAMS["sell_confirm_rounds"] = 1
        m.PARAMS["sell_confirm_sec"] = 0
        m.PARAMS["sell_confirm_rebound_pct"] = 0
        self.placed = []
        self.now = MOMENT.timestamp()
        self.positions = {}
        self.orders = []
        self.buy_signal = None
        self.sell_signal = None
        self.detail = None
        m._PORTED_RULES.clear()
        # 2026-12-29: bull 只剩线位移，合成买单改走受白名单管的移植腿
        m.PARAMS["enabled_strategies"] = list(
            m.PARAMS.get("enabled_strategies") or []) + ["fac_stop_rebuy_probe"]
        m._PORTED_RULES["fac_stop_rebuy_probe"] = (
            lambda p, c: (dict(self.buy_signal) if self.buy_signal else None),
            "fac_stop_rebuy_probe")
        self._reset_state()
        # 所有副作用与外部取数换成桩：本组只判 run_round 的闸门与卖单分支。
        m._now_ts = lambda: self.now
        m._live_orders = lambda: (list(self.orders), True)
        m._positions = lambda: dict(self.positions)
        m._cash = lambda: 100000.0
        m._account_total_asset = lambda: 100000.0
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
        m.rule_pullback_buy = lambda p, c: (
            dict(self.buy_signal) if self.buy_signal else None)
        m.rule_take_profit = lambda p, c: None
        m.rule_take_profit_clear = lambda p, c: None
        m.rule_reduce_position = lambda p, c: None
        m.rule_stop_loss = lambda p, c: (
            dict(self.sell_signal) if self.sell_signal else None)
        m.rule_no_new_order_window = lambda p, c: (True, "")
        m.rule_ops_frequency_ok = lambda p, c: True
        m.rule_fillable = lambda p, c, side: (True, "")

    def tearDown(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.saved_params)

    def _reset_state(self):
        self.mod._STATE.clear()
        self.mod._STATE.update({
            "acct": "8001", "acct_ok": True, "acct_type": "", "ops": [],
            "cancel_tried": [], "warned": {}, "last_round": 0.0,
            "sent": set(), "buy_intents": set(), "buy_amounts": {},
            "buy_seen": {}, "basis": {}, "basis_day": "",
            "sell_obs": {}, "sell_obs_day": "",
            "stop_fired": set(), "tp_fired": set(), "tp_stage_mem": {},
            "open_buys": {}, "open_buys_day": "",
            "buy_tries": {}, "buy_tries_day": "",
        })

    def _tick(self):
        return {"lastPrice": 9.0, "lastClose": 10.0, "open": 9.5,
                "high": 9.8, "low": 8.9, "volume": 100000,
                "amount": 900000.0, "askPrice": [9.01], "bidPrice": [9.0]}

    def _round(self, moment=None):
        ctx = _FakeCtx({SYM: self._tick()}, detail=self.detail)
        return self.mod.run_round(ctx, moment or MOMENT)

    def _buy(self, **over):
        sig = {"side": "buy", "symbol": SYM, "short_code": "BK600000",
               "qty": 1000, "price": 9.7, "amount": 9700.0}
        sig.update(over)
        self.buy_signal = sig
        return sig

    def test_stop_rebuy_block_blocks_new_and_add(self):
        # 当日已放置 SL/RD 后，同票 new/add 买信号被回补闸跳过。
        self._buy()
        self.mod._STATE["stop_fired"].add((DAY, "600000"))
        summary = self._round()
        reasons = [s["reason"] for s in summary["skipped"]]
        self.assertIn("stop_loss_rebuy_block", reasons)
        self.assertEqual(self.placed, [])
        # add 意图同样被拦。
        self._reset_state()
        self.positions = {SYM: {"qty": 1000, "cost": 10.0, "can_use": 1000,
                                "market_value": 10000.0}}
        self._buy()
        self.mod._STATE["stop_fired"].add((DAY, "600000"))
        summary = self._round()
        self.assertIn("stop_loss_rebuy_block",
                      [s["reason"] for s in summary["skipped"]])
        self.assertEqual(self.placed, [])

    def test_stop_rebuy_block_t_leg_exempt_and_switch_off(self):
        # T 腿短码 t0: 走独立额度链，不受 stop_loss_rebuy_block 拦截。
        self._buy(short_code="t0:T1")
        self.mod._STATE["stop_fired"].add((DAY, "600000"))
        summary = self._round()
        self.assertNotIn("stop_loss_rebuy_block",
                         [s["reason"] for s in summary["skipped"]])
        # 关闭开关后 new 买信号不再以该原因被拦。
        self._reset_state()
        self.mod.PARAMS["stop_loss_rebuy_block"] = False
        self._buy()
        self.mod._STATE["stop_fired"].add((DAY, "600000"))
        summary = self._round()
        self.assertNotIn("stop_loss_rebuy_block",
                         [s["reason"] for s in summary["skipped"]])

    def test_tp_rebuy_block_stays_independent_and_ordered(self):
        # tp_rebuy_block 仍在 stop 闸之前独立生效；两者同时命中先报 tp。
        self._buy()
        self.mod._STATE["tp_fired"].add((DAY, "600000"))
        summary = self._round()
        self.assertIn("tp_rebuy_block",
                      [s["reason"] for s in summary["skipped"]])
        self._reset_state()
        self._buy()
        self.mod._STATE["tp_fired"].add((DAY, "600000"))
        self.mod._STATE["stop_fired"].add((DAY, "600000"))
        summary = self._round()
        reasons = [s["reason"] for s in summary["skipped"]]
        self.assertIn("tp_rebuy_block", reasons)
        self.assertNotIn("stop_loss_rebuy_block", reasons)

    def test_sell_can_use_unknown_and_clip(self):
        self.sell_signal = {"side": "sell", "kind": "stop_loss", "symbol": SYM,
                            "short_code": "SL600000", "qty": 1000,
                            "price": 9.0, "amount": 9000.0}
        # can_use 不可读 -> fail-closed 拒卖。
        self.positions = {SYM: {"qty": 1000, "cost": 10.0, "can_use": None,
                                "market_value": 10000.0}}
        summary = self._round()
        self.assertEqual(self.placed, [])
        self.assertIn("can_use_unknown",
                      [s["reason"] for s in summary["skipped"]])
        # qty > can_use(250) -> 截到整手 200；9.00 低于板价下沿 9.01 被夹到 9.01。
        self._reset_state()
        self.positions = {SYM: {"qty": 1000, "cost": 10.0, "can_use": 250,
                                "market_value": 10000.0}}
        self._buy_sell_round()
        self.assertEqual(len(self.placed), 1)
        self.assertEqual(self.placed[0]["qty"], 200)
        self.assertAlmostEqual(self.placed[0]["price"], 9.01, places=2)
        self.assertEqual(self.placed[0].get("limit_source"), "tick_prev")

    def _buy_sell_round(self):
        self.sell_signal = {"side": "sell", "kind": "stop_loss", "symbol": SYM,
                            "short_code": "SL600000", "qty": 1000,
                            "price": 9.0, "amount": 9000.0}
        return self._round()

    def test_sell_limit_down_clamp_and_unknown_refusal(self):
        # 2026-12-29 explicit rollback: old price-clamp test turns fresh recheck off.
        self.mod.PARAMS["protective_fresh_recheck_enabled"] = False
        # 下跌封板/跌停价：低于跌停的卖限价被夹到盒内 DownStopPrice。
        self.positions = {SYM: {"qty": 1000, "cost": 10.0, "can_use": 1000,
                                "market_value": 10000.0}}
        self.detail = {"UpStopPrice": 11.0, "DownStopPrice": 9.0}
        self.sell_signal = {"side": "sell", "kind": "stop_loss", "symbol": SYM,
                            "short_code": "SL600000", "qty": 1000,
                            "price": 8.5, "amount": 8500.0}
        summary = self._round()
        self.assertEqual(len(self.placed), 1, summary)
        self.assertAlmostEqual(self.placed[0]["price"], 9.0, places=2)
        self.assertEqual(self.placed[0].get("limit_source"), "instrument")
        # 板价完全不可知 -> sell_limit_unknown fail-closed，不产生板外限价。
        self._reset_state()
        self.placed = []
        self.detail = None
        self.mod.PARAMS["tp_plan"] = None
        self.sell_signal = {"side": "sell", "kind": "stop_loss", "symbol": SYM,
                            "short_code": "SL600000", "qty": 1000,
                            "price": 8.5, "amount": 8500.0}
        summary = self._round()
        self.assertEqual(self.placed, [])
        self.assertIn("sell_limit_unknown",
                      [s["reason"] for s in summary["skipped"]])

    def test_round_at_145201_places_nothing(self):
        # 14:52:01 整轮被时段白名单拒绝：卖单（含止损）不得挂到集合竞价。
        self.positions = {SYM: {"qty": 1000, "cost": 10.0, "can_use": 1000,
                                "market_value": 10000.0}}
        self.sell_signal = {"side": "sell", "kind": "stop_loss", "symbol": SYM,
                            "short_code": "SL600000", "qty": 1000,
                            "price": 9.0, "amount": 9000.0}
        self._buy()
        late = datetime(2026, 12, 17, 14, 52, 1, tzinfo=CN)
        summary = self._round(late)
        self.assertEqual(self.placed, [])
        self.assertEqual(summary["reason"], "outside_trading_session")
        self.assertIn("outside_trading_session",
                      [s["reason"] for s in summary["skipped"]])


if __name__ == "__main__":
    unittest.main()
