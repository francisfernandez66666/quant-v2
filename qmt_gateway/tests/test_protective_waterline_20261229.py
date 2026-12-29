# test_protective_waterline_20261229.py -- PROTECTIVE-WATERLINE behavior locks.
#
# Pure ASCII. Covers frozen protective cost, waterline veto, fresh recheck,
# held-only high-frequency protection channel, legacy removal, and the fixed
# protective diagnostic log/uplink contract. All clocks are injected; TZ=UTC
# must stay green.
import ast
import builtins
import copy
import importlib.util
import inspect
import json
import os
import sys
import unittest
from datetime import datetime, timedelta, timezone
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, GATEWAY)

import local_executor as lex  # noqa: E402

_SRC_PATH = os.path.join(GATEWAY, "qmt_internal_strategy.py")
_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_waterline_20261229", _SRC_PATH)
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)

# The sandbox template relies on the rule layer names being injected at bake
# time. Mirror the production artifact by pulling every missing public name
# from local_executor (keep independent PARAMS/_STATE dicts on each module).
for _name in dir(lex):
    if _name.startswith("__") or _name in ("PARAMS", "_STATE", "_PORTED_RULES"):
        continue
    if not hasattr(mod, _name):
        setattr(mod, _name, getattr(lex, _name))

BAKED = copy.deepcopy(lex.PARAMS)
BASE_STATE = copy.deepcopy(mod._STATE)
BASE_LEX_PARAMS = copy.deepcopy(lex.PARAMS)
CN = timezone(timedelta(hours=8))
DAY = "20261229"
SYM = "600721.SH"
T0 = datetime(2026, 12, 29, 9, 41, 0, tzinfo=CN).timestamp()
MOMENT = datetime(2026, 12, 29, 10, 30, 0, tzinfo=CN)
_MISSING = object()

PROTECTIVE_KEYS = (
    "protective_cost_freeze_enabled", "protective_waterline_enabled",
    "protective_fresh_recheck_enabled", "protective_held_fresh_tick_enabled",
    "held_protect_channel_enabled", "held_protect_poll_interval_sec",
    "full_scan_batch_symbols", "full_scan_slices_per_tick",
)


def _raw_tick(last, bid=None, ask=None, prev_close=None, low=None, high=None):
    raw = {"lastPrice": last,
           "lastClose": last if prev_close is None else prev_close,
           "open": last, "high": last if high is None else high,
           "low": last if low is None else low,
           "volume": 1000, "amount": last * 1000}
    if bid is not None:
        raw["bidPrice"] = [bid]
    if ask is not None:
        raw["askPrice"] = [ask]
    return raw


class FakeContext(object):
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


def _ctx(**over):
    c = {
        "symbol": SYM, "day": DAY, "weekday": 2, "closed_days": [],
        "hhmm": "10:30", "trading_day": True, "last_price": 9.2,
        "prev_close": 9.5, "volume_ratio": 1.0, "position_qty": 1100,
        "can_use_qty": 1100, "position_cost": 9.8284,
        "protective_cost": 9.17, "bid1": 9.19, "ask1": 9.20,
        "bid2": None, "ask2": None,
    }
    c.update(over)
    return c


def _sig(kind="stop_loss", short="SL600721", price=8.45, qty=1100):
    return {"symbol": SYM, "side": "sell", "kind": kind,
            "short_code": short, "price": price,
            "amount": round(qty * price, 2), "qty": qty}


# 基类：统一保存/恢复参数与状态，隔离各用例副作用。
class _Base(unittest.TestCase):
    def setUp(self):
        self._saved_mod_params = copy.deepcopy(mod.PARAMS)
        self._saved_lex_params = copy.deepcopy(lex.PARAMS)
        self._saved_state = copy.deepcopy(mod._STATE)
        self._saved_lex_state = copy.deepcopy(getattr(lex, "_STATE", None))
        self._patched = {}
        self.logs = []
        mod.PARAMS.clear()
        mod.PARAMS.update(copy.deepcopy(BAKED))
        lex.PARAMS.clear()
        lex.PARAMS.update(copy.deepcopy(BAKED))
        mod._STATE.clear()
        mod._STATE.update(copy.deepcopy(BASE_STATE))
        mod._PORTED_RULES.clear()
        self.patch(mod, "_log", lambda text: self.logs.append(str(text)))
        self.patch(mod, "_now_ts", lambda: T0)

    # 收尾：逐个还原打桩并恢复 PARAMS/_STATE。
    def tearDown(self):
        for name, value in list(self._patched.items()):
            if value is _MISSING:
                try:
                    delattr(mod, name)
                except AttributeError:
                    pass
            else:
                setattr(mod, name, value)
        mod.PARAMS.clear()
        mod.PARAMS.update(self._saved_mod_params)
        lex.PARAMS.clear()
        lex.PARAMS.update(self._saved_lex_params)
        mod._STATE.clear()
        mod._STATE.update(self._saved_state)

    def patch(self, obj, name, value):
        if name not in self._patched:
            self._patched[name] = getattr(obj, name, _MISSING)
        setattr(obj, name, value)

    def setp(self, **over):
        for k, v in over.items():
            mod.PARAMS[k] = v
            lex.PARAMS[k] = v

    def state(self, **over):
        for k, v in over.items():
            mod._STATE[k] = v


class CostFreezeTest(_Base):
    def test_600721_frozen_cost_uses_tp_plan_replay(self):
        self.setp(protective_cost_freeze_enabled=True)
        cost, src = mod._protective_cost_of(
            SYM, DAY, {"cost": 9.8284, "qty": 1100},
            {"cost": 9.17, "prev_close": 9.5})
        self.assertAlmostEqual(cost, 9.17)
        self.assertEqual(src, "tp_plan")
        cctx = _ctx(last_price=8.55, position_qty=1100)
        lines = lex._stop_loss_lines(lex.PARAMS, cctx)
        self.assertAlmostEqual(lines["sl_ratio"], 0.93)
        self.assertIsNone(lex.rule_stop_loss(lex.PARAMS, cctx))
        # Control: same old counter cost with the freeze switch off still fires.
        lex.PARAMS["protective_cost_freeze_enabled"] = False
        old = _ctx(last_price=8.55, position_cost=9.8284,
                   protective_cost=None)
        hit = lex.rule_stop_loss(lex.PARAMS, old)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "stop_loss")

    def test_600721_counter_higher_never_overrides_replay(self):
        self.setp(protective_cost_freeze_enabled=True)
        cctx = _ctx(protective_cost=9.17, position_cost=9.8284)
        self.assertAlmostEqual(
            lex._protective_cost(lex.PARAMS, cctx), 9.17)
        cost, src = mod._protective_cost_of(
            SYM, DAY, {"cost": 9.8284, "qty": 1100},
            {"cost": 9.17})
        self.assertAlmostEqual(cost, 9.17)
        self.assertEqual(src, "tp_plan")

    def test_freeze_day_rollover_keeps_episode_cost(self):
        self.setp(protective_cost_freeze_enabled=True)
        self.assertAlmostEqual(mod._basis_of(SYM, "20261229", 10.0, 1000), 10.0)
        self.assertAlmostEqual(mod._basis_of(SYM, "20261230", 12.0, 1000), 10.0)
        self.assertAlmostEqual(mod._basis_of(SYM, "20261230", 12.0, 0), 10.0)
        self.assertAlmostEqual(
            mod._basis_of(SYM, "20261230", 12.0, 500), 12.0)

    def test_freeze_reduce_keeps_cost_add_adopts_blend(self):
        self.setp(protective_cost_freeze_enabled=True)
        self.assertAlmostEqual(mod._basis_of(SYM, DAY, 10.0, 1000), 10.0)
        self.assertAlmostEqual(mod._basis_of(SYM, DAY, 11.0, 600), 10.0)
        self.assertAlmostEqual(mod._basis_of(SYM, DAY, 11.5, 1500), 11.5)

    # 冻结源降级：无 tp_plan 走 episode，再无则走柜台并记录 counter。
    def test_freeze_falls_back_episode_then_counter(self):
        self.setp(protective_cost_freeze_enabled=True)
        self.assertEqual(
            mod._protective_cost_of("600721.SH", DAY, {"cost": 9.8, "qty": 1000}, None),
            (9.8, "counter"))
        self.assertEqual(
            mod._protective_cost_of("600721.SH", DAY, {"cost": 10.5, "qty": 800}, {}),
            (9.8, "episode"))
        self.assertEqual(
            mod._protective_cost_of("000001.SZ", DAY, {"cost": 12.0, "qty": 500}, {}),
            (12.0, "counter"))
        self.assertEqual(
            mod._protective_cost_of("000002.SZ", DAY, {}, {}), (None, "none"))
        self.assertIsNone(lex._protective_cost(
            lex.PARAMS, _ctx(protective_cost=None, position_cost=None)))

    # 无老仓豁免：即便传旧老仓参数，仍按冻结成本与水位否决。
    def test_freeze_no_legacy_exemption(self):
        self.setp(protective_cost_freeze_enabled=True,
                  protective_waterline_enabled=True,
                  stop_loss_ratio=1.05, reduce_position_ratio=1.05,
                  stop_loss_adaptive_enabled=False,
                  stop_loss_probe_guard_enabled=False)
        cctx = _ctx(last_price=9.20, protective_cost=9.17,
                    position_cost=9.8284,
                    legacy_position_codes=["600721.SH"])
        self.assertAlmostEqual(
            lex._protective_cost(lex.PARAMS, cctx), 9.17)
        self.assertIsNone(lex.rule_stop_loss(lex.PARAMS, cctx))
        self.assertEqual(cctx.get("_waterline_reason"), "above_water")
        src = open(os.path.join(GATEWAY, "local_executor.py"),
                   encoding="utf-8").read()
        self.assertNotIn("_legacy_position", src)

    # 冻结清理：清仓或零持仓代码从 basis/protective_basis 剔除。
    def test_freeze_prune_removes_cleared_symbol(self):
        self.setp(protective_cost_freeze_enabled=True)
        mod._protective_cost_of("600721.SH", DAY, {"cost": 9.17, "qty": 100}, {})
        mod._protective_cost_of("000001.SZ", DAY, {"cost": 12.0, "qty": 100}, {})
        mod._STATE["basis"] = {"600721.SH": {"cost": 9.17, "qty": 100},
                               "000001.SZ": {"cost": 12.0, "qty": 100}}
        mod._basis_prune({"600721.SH": {"qty": 100},
                          "000001.SZ": {"qty": 0}})
        self.assertIn("600721.SH", mod._STATE["protective_basis"])
        self.assertNotIn("000001.SZ", mod._STATE["protective_basis"])
        self.assertNotIn("000001.SZ", mod._STATE["basis"])
        self.assertEqual(
            mod._protective_cost_of("000001.SZ", DAY,
                                    {"cost": 13.0, "qty": 200}, {}),
            (13.0, "counter"))

    def test_freeze_switch_off_is_byte_identical(self):
        self.setp(protective_cost_freeze_enabled=False)
        self.assertAlmostEqual(mod._basis_of(SYM, "20261229", 10.0, 1000), 10.0)
        self.assertAlmostEqual(mod._basis_of(SYM, "20261230", 12.0, 1000), 12.0)
        cctx = _ctx(protective_cost=9.17, position_cost=9.8284)
        self.assertAlmostEqual(
            lex._protective_cost(lex.PARAMS, cctx), 9.8284)


class WaterlineTest(_Base):
    def test_waterline_deep_water_still_fires(self):
        self.setp(protective_waterline_enabled=True,
                  protective_cost_freeze_enabled=True)
        cctx = _ctx(last_price=8.40, protective_cost=9.17,
                    position_cost=9.17, bid1=8.39)
        hit = lex.rule_stop_loss(lex.PARAMS, cctx)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "stop_loss")
        self.assertNotIn("_waterline_reason", cctx)

    def test_waterline_above_cost_blocks_protective(self):
        self.setp(protective_waterline_enabled=True,
                  protective_cost_freeze_enabled=True,
                  stop_loss_ratio=1.05, reduce_position_ratio=1.05,
                  stop_loss_adaptive_enabled=False,
                  stop_loss_probe_guard_enabled=False)
        c1 = _ctx(last_price=9.20, protective_cost=9.17,
                  position_cost=9.17)
        self.assertIsNone(lex.rule_stop_loss(lex.PARAMS, c1))
        self.assertEqual(c1.get("_waterline_reason"), "above_water")
        c2 = _ctx(last_price=9.20, protective_cost=9.17,
                  position_cost=9.17)
        self.assertIsNone(lex.rule_reduce_position(lex.PARAMS, c2))
        self.assertEqual(c2.get("_waterline_reason"), "above_water")

    def test_waterline_recovered_above_line_clears_obs_monotonic(self):
        self.setp(protective_waterline_enabled=True,
                  sell_confirm_monotonic_enabled=True,
                  sell_confirm_reset_buffer_pct=0.5)
        line = 8.5
        mod._STATE["sell_lines"] = {(DAY, SYM, "stop_loss"): line}
        mod._STATE["sell_obs_day"] = DAY
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0, 8.4))
        key = (DAY, SYM, "stop_loss")
        self.assertIn(key, mod._STATE["sell_obs"])
        # Above line*(1+buf): clear even under monotonic risk window.
        mod._sell_obs_clear(DAY, SYM, "stop_loss", 8.60)
        self.assertNotIn(key, mod._STATE["sell_obs"])
        # Recreate, then oscillate inside the buffer band: keep the entry.
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0, 8.4))
        self.assertIn(key, mod._STATE["sell_obs"])
        mod._sell_obs_clear(DAY, SYM, "stop_loss", 8.52)
        self.assertIn(key, mod._STATE["sell_obs"])

    # 水位清窗后再次入水：确认窗口从新时点重新计时。
    def test_waterline_reentry_starts_new_window(self):
        self.setp(protective_waterline_enabled=True,
                  sell_confirm_monotonic_enabled=True)
        mod._STATE["sell_lines"] = {(DAY, SYM, "stop_loss"): 8.5}
        mod._STATE["sell_obs_day"] = DAY
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0, 8.4))
        mod._sell_obs_clear(DAY, SYM, "stop_loss", 8.60)
        self.assertNotIn((DAY, SYM, "stop_loss"), mod._STATE["sell_obs"])
        later = T0 + 600
        self.assertFalse(
            mod._confirm_sell(DAY, SYM, "stop_loss", later, 8.4))
        e = mod._STATE["sell_obs"][(DAY, SYM, "stop_loss")]
        self.assertEqual(e["since"], later)
        self.assertEqual(e["first_hit_at"], later)
        self.assertEqual(e["rounds"], 1)

    def test_confirm_sell_expired_but_recovered_returns_false(self):
        self.setp(protective_waterline_enabled=True,
                  sell_confirm_monotonic_enabled=True,
                  sell_confirm_window_min_stop_loss=5,
                  sell_confirm_reset_buffer_pct=0.5)
        mod._STATE["sell_lines"] = {(DAY, SYM, "stop_loss"): 8.5}
        mod._STATE["sell_obs_day"] = DAY
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0, 8.4))
        # Expired (>5m) but recovered above line*(1+buf): must not confirm.
        self.assertFalse(
            mod._confirm_sell(DAY, SYM, "stop_loss", T0 + 400, 8.60))
        self.assertNotIn((DAY, SYM, "stop_loss"), mod._STATE["sell_obs"])
        self.assertIn(mod._sell_pending_reason(DAY, SYM, "stop_loss"),
                      ("sell_confirm_pending", "sell_confirm_rebound"))

    def test_probe_guard_vetoes_under_waterline_mono(self):
        self.setp(protective_waterline_enabled=True,
                  protective_cost_freeze_enabled=True,
                  sell_confirm_monotonic_enabled=True,
                  stop_loss_adaptive_enabled=True,
                  stop_loss_probe_guard_enabled=True,
                  stop_loss_probe_open_windows=[["09:30", "09:45"]])
        base = dict(last_price=9.28, protective_cost=10.0,
                    position_cost=10.0, prev_close=10.0,
                    volume_ratio=1.0, flow_today_pct=0.0, vwap_dev=0.0,
                    hhmm="09:35", bid1=9.27)
        c1 = _ctx(**base)
        self.assertIsNone(lex.rule_stop_loss(lex.PARAMS, c1))
        self.assertEqual(c1.get("_stop_guard_reason"), "stop_loss_probe")
        # Rollback: waterline off keeps the 12-25 diagnostic-only probe path.
        lex.PARAMS["protective_waterline_enabled"] = False
        c2 = _ctx(**base)
        hit = lex.rule_stop_loss(lex.PARAMS, c2)
        self.assertIsNotNone(hit)
        self.assertEqual(c2.get("_stop_guard_reason"), "stop_loss_probe")

    # 水位只约束保护腿：止盈与止盈清仓不受否决影响。
    def test_waterline_take_profit_unaffected(self):
        self.setp(protective_waterline_enabled=True,
                  protective_cost_freeze_enabled=True)
        c1 = _ctx(last_price=10.0, protective_cost=9.17,
                  position_cost=9.17, tp_known=True, tp_manual=False,
                  tp_stage=0, tp_peak=10.8, prev_close=9.8, bid1=9.99)
        sig = lex.rule_take_profit(lex.PARAMS, c1)
        self.assertIsNotNone(sig)
        self.assertEqual(sig["kind"], "take_profit")
        self.assertNotIn("_waterline_reason", c1)
        c2 = _ctx(last_price=10.0, protective_cost=9.17,
                  position_cost=9.17, tp_known=True, tp_manual=False,
                  tp_stage=1, tp_peak=10.8, prev_close=9.8, bid1=9.99)
        sig2 = lex.rule_take_profit_clear(lex.PARAMS, c2)
        self.assertIsNotNone(sig2)
        self.assertEqual(sig2["kind"], "take_profit_clear")

    # 开关回滚：水位/冻结/fresh 全关时逐字节回到旧保护行为。
    def test_waterline_switch_off_old_behaviour(self):
        self.setp(protective_waterline_enabled=False,
                  protective_cost_freeze_enabled=False,
                  protective_fresh_recheck_enabled=False,
                  protective_held_fresh_tick_enabled=False,
                  sell_confirm_monotonic_enabled=True,
                  stop_loss_ratio=1.05, reduce_position_ratio=1.05,
                  stop_loss_adaptive_enabled=False,
                  stop_loss_probe_guard_enabled=False)
        cctx = _ctx(last_price=9.20, position_cost=9.17,
                    protective_cost=None)
        self.assertIsNotNone(lex.rule_stop_loss(lex.PARAMS, cctx))
        self.assertIsNotNone(lex.rule_reduce_position(lex.PARAMS, cctx))
        mod._STATE["sell_lines"] = {(DAY, SYM, "stop_loss"): 8.5}
        mod._STATE["sell_obs_day"] = DAY
        self.assertFalse(mod._confirm_sell(DAY, SYM, "stop_loss", T0, 8.4))
        # Legacy monotonic: above-line move never clears a risk window.
        mod._sell_obs_clear(DAY, SYM, "stop_loss", 8.60)
        self.assertIn((DAY, SYM, "stop_loss"), mod._STATE["sell_obs"])

    # 出厂值锁：八枚新静态键在 JSON/baked 中均为 live 值。
    def test_waterline_defaults_live_on(self):
        raw = json.loads(open(
            os.path.join(GATEWAY, "local_executor_params.json"),
            encoding="utf-8").read())["params"]
        for key in ("protective_cost_freeze_enabled",
                    "protective_waterline_enabled",
                    "protective_fresh_recheck_enabled",
                    "protective_held_fresh_tick_enabled",
                    "held_protect_channel_enabled"):
            self.assertIs(raw[key], True, key)
            self.assertIs(BAKED[key], True, key)
            self.assertIs(mod.PARAMS[key], True, key)
        self.assertEqual(float(raw["held_protect_poll_interval_sec"]), 2.0)
        self.assertEqual(raw["full_scan_batch_symbols"], 120)
        self.assertEqual(raw["full_scan_slices_per_tick"], 1)


class FreshRecheckTest(_Base):
    def _ctx_fresh(self, last=9.05):
        return FakeContext(ticks={"600721.SH": _raw_tick(
            last, bid=last - 0.01, ask=last, prev_close=9.5)})

    # fresh 复核否决：现价回升过水位时跳过发单并留痕。
    def test_fresh_veto_above_water(self):
        self.setp(protective_fresh_recheck_enabled=True,
                  protective_waterline_enabled=True,
                  protective_cost_freeze_enabled=True)
        cctx = _ctx(last_price=8.47, protective_cost=9.17,
                    position_cost=9.17)
        out = FakeContext(ticks={"600721.SH": _raw_tick(9.05, bid=9.04)})
        sig, ok, why = mod._fresh_protective_verify(
            out, SYM, _sig(), cctx, DAY, 8.39)
        self.assertFalse(ok)
        self.assertEqual(why, "protective_fresh_veto_recovered")
        self.patch(mod, "_place", lambda *a, **k: (True, "ok"))
        self.patch(mod, "_clamp_sell_price",
                   lambda *a, **k: (8.45, "tick_prev"))
        self.setp(sell_price_refresh_enabled=False)
        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(out, SYM, cctx, _sig(), DAY, summary, 8.39)
        self.assertEqual(summary["placed"], [])
        self.assertTrue(any(r.get("code") == SYM and
                            r.get("reason") == "protective_fresh_veto_recovered"
                            for r in summary["skipped"]), summary)
        self.assertTrue(any("PROTECTIVE_FRESH_CHECK v=1" in x for x in self.logs))

    def test_fresh_veto_600721_stale_snapshot(self):
        self.setp(protective_fresh_recheck_enabled=True,
                  protective_waterline_enabled=True,
                  protective_cost_freeze_enabled=True)
        cctx = _ctx(last_price=8.47, protective_cost=9.17,
                    position_cost=9.17)
        # Snapshot 8.47 stale; fresh 8.54 recovered above line 8.39055 -> veto.
        stale = FakeContext(ticks={"600721.SH": _raw_tick(8.54, bid=8.53)})
        sig, ok, why = mod._fresh_protective_verify(
            stale, SYM, _sig(price=8.47), cctx, DAY, 8.39055)
        self.assertFalse(ok)
        self.assertEqual(why, "protective_fresh_veto_recovered")
        # Fresh 8.38 remains in deep water (<= line): pass and let hit refresh
        # price from fresh bid1. Use line 8.39055.
        # 深水体验：fresh 8.38 仍在线下，进入发单分支并按 fresh bid 重算。
        deep = FakeContext(ticks={"600721.SH": _raw_tick(8.38, bid=8.37)})
        sig, ok, why = mod._fresh_protective_verify(
            deep, SYM, _sig(price=8.47), cctx, DAY, 8.39055)
        self.assertTrue(ok, why)
        self.patch(mod, "_place", lambda *a, **k: (True, "ok"))
        self.patch(mod, "_clamp_sell_price",
                   lambda *a, **k: (float(a[2]), "tick_prev"))
        placed = []
        self.patch(mod, "_place",
                   lambda ci, s: (placed.append(dict(s)) or True, "ok"))
        self.setp(sell_price_refresh_enabled=True, tp_sell_hit_enabled=True,
                  exec_price_policy_enabled=False, lot_size=100)
        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(deep, SYM, cctx, _sig(price=8.47),
                                  DAY, summary, 8.39055)
        self.assertEqual(len(placed), 1, summary)
        self.assertAlmostEqual(placed[0]["price"], 8.36, places=2)
        self.assertTrue(any("sell_hit_refresh" in x for x in self.logs))

    # fresh 不可得：无有效 last/bid 时 fail-closed，跳过下单。
    def test_fresh_unavailable_fail_closed(self):
        self.setp(protective_fresh_recheck_enabled=True,
                  protective_waterline_enabled=True)
        cctx = _ctx(last_price=8.47, protective_cost=9.17,
                    position_cost=9.17)
        for bad in (FakeContext(fail=True), FakeContext(ticks={}),
                    FakeContext(ticks={"600721.SH": {"lastPrice": 0,
                                                      "bidPrice": [0]}})):
            sig, ok, why = mod._fresh_protective_verify(
                bad, SYM, _sig(price=8.47), cctx, DAY, 8.39)
            self.assertFalse(ok)
            self.assertEqual(why, "protective_fresh_unavailable")
        called = []
        self.patch(mod, "_apply_sell_hit_refresh",
                   lambda *a, **k: (called.append(1) or (a[2], True, "ok")))
        self.patch(mod, "_place", lambda *a, **k: (called.append(2) or (True, "ok")))
        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(FakeContext(ticks={}), SYM, cctx,
                                  _sig(price=8.47), DAY, summary, 8.39)
        self.assertEqual(called, [])
        self.assertTrue(any(r.get("reason") == "protective_fresh_unavailable"
                            for r in summary["skipped"]), summary)

    # 顺序锁：fresh 复核先于执行价策略分支，止盈腿不重复校验。
    def test_fresh_recheck_runs_before_policy_branch(self):
        self.setp(protective_fresh_recheck_enabled=True,
                  protective_waterline_enabled=True,
                  protective_cost_freeze_enabled=True,
                  sell_price_refresh_enabled=True,
                  tp_sell_hit_enabled=True)
        cctx = _ctx(last_price=8.47, protective_cost=9.17,
                    position_cost=9.17)
        out = FakeContext(ticks={"600721.SH": _raw_tick(9.05, bid=9.04)})
        spy = []
        self.patch(mod, "_exec_price_at_placement",
                   lambda *a, **k: (spy.append("exec") or (a[4], True, "ok")))
        self.patch(mod, "_apply_sell_hit_refresh",
                   lambda *a, **k: (spy.append("hit") or (a[2], True, "ok")))
        self.patch(mod, "_clamp_sell_price",
                   lambda *a, **k: (8.45, "tick_prev"))
        self.patch(mod, "_place", lambda *a, **k: (spy.append("place") or (True, "ok")))
        for policy in (False, True):
            mod.PARAMS["exec_price_policy_enabled"] = policy
            spy.clear()
            summary = {"placed": [], "skipped": []}
            mod._run_round_sell_order(out, SYM, cctx, _sig(),
                                      DAY, summary, 8.39)
            self.assertEqual(spy, [], policy)
        # Non-protective leg never enters the fresh recheck helper.
        self.patch(mod, "_fresh_protective_verify",
                   lambda *a, **k: (spy.append("verify") or (a[2], True, "ok")))
        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(out, SYM, cctx,
                                  _sig(kind="take_profit", short="TP600721"),
                                  DAY, summary, 8.39)
        self.assertNotIn("verify", spy)
        # With fresh still in deep water, policy branch does run.
        deep = FakeContext(ticks={"600721.SH": _raw_tick(8.38, bid=8.37)})
        mod.PARAMS["exec_price_policy_enabled"] = True
        spy.clear()
        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(deep, SYM, cctx, _sig(),
                                  DAY, summary, 8.39055)
        self.assertIn("exec", spy)

    # 持仓 fresh tick：只覆盖命名空间快照中对应持仓票，失败回退批量快照。
    def test_held_fresh_tick_overrides_snapshot_for_held_only(self):
        self.setp(protective_held_fresh_tick_enabled=True)
        self.setp(protective_fresh_recheck_enabled=False)
        mod._STATE["round_moment"] = MOMENT
        mod._STATE["round_tick_ns"] = "full"
        mod._STATE["tick_snapshot"] = {
            SYM: {"last_price": 8.47, "bid1": 8.46},
            "000001.SZ": {"last_price": 10.0, "bid1": 9.99},
        }
        mod._STATE["tick_snapshot_round"] = MOMENT
        ctx = FakeContext(ticks={SYM: _raw_tick(8.38, bid=8.37)})
        positions = {SYM: {"qty": 1100, "cost": 9.8284}}
        mod._held_fresh_tick_refresh(ctx, SYM, positions)
        self.assertAlmostEqual(mod._tick_of(ctx, SYM)["last_price"], 8.38)
        self.assertAlmostEqual(
            mod._tick_of(ctx, "000001.SZ")["last_price"], 10.0)
        # Fresh failure falls back to the batch snapshot without crashing.
        mod._STATE["tick_snapshot"][SYM] = {"last_price": 8.47, "bid1": 8.46}
        mod._STATE["tick_snapshot_round"] = MOMENT
        bad = FakeContext(fail=True)
        mod._held_fresh_tick_refresh(bad, SYM, positions)
        self.assertAlmostEqual(mod._tick_of(bad, SYM)["last_price"], 8.47)
        # Switch off: old batch value stays byte-for-byte.
        mod.PARAMS["protective_held_fresh_tick_enabled"] = False
        fresh = FakeContext(ticks={SYM: _raw_tick(8.38, bid=8.37)})
        mod._held_fresh_tick_refresh(fresh, SYM, positions)
        self.assertAlmostEqual(mod._tick_of(fresh, SYM)["last_price"], 8.47)

    # 回滚锁：fresh 复核关闭时不调用新 helper，旧刷新链保持原样。
    def test_fresh_recheck_switch_off_old_refresh_unchanged(self):
        self.setp(protective_fresh_recheck_enabled=False,
                  protective_waterline_enabled=False,
                  sell_price_refresh_enabled=True,
                  tp_sell_hit_enabled=True,
                  exec_price_policy_enabled=False)
        cctx = _ctx(last_price=8.47, protective_cost=9.17,
                    position_cost=9.17)
        out = FakeContext(ticks={"600721.SH": _raw_tick(8.38, bid=8.37)})
        called = []
        self.patch(mod, "_fresh_protective_verify",
                   lambda *a, **k: (called.append("verify") or (a[2], True, "")))
        self.patch(mod, "_place", lambda ci, s: (called.append("place") or (True, "ok")))
        self.patch(mod, "_clamp_sell_price",
                   lambda *a, **k: (float(a[2]), "tick_prev"))
        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(out, SYM, cctx, _sig(price=8.47),
                                  DAY, summary, 8.39)
        self.assertEqual(called, ["place"])
        # Direct helper call returns unchanged when the switch is off.
        sig, ok, why = mod._fresh_protective_verify(
            FakeContext(fail=True), SYM, _sig(), cctx, DAY, 8.39)
        self.assertTrue(ok)
        self.assertEqual(why, "")

    def test_600721_end_to_end_no_liquidation(self):
        self.setp(protective_cost_freeze_enabled=True,
                  protective_waterline_enabled=True,
                  protective_fresh_recheck_enabled=True,
                  protective_held_fresh_tick_enabled=True,
                  sell_confirm_monotonic_enabled=True,
                  sell_confirm_window_min_stop_loss=5,
                  stop_loss_adaptive_enabled=True,
                  stop_loss_probe_guard_enabled=False,
                  sell_price_refresh_enabled=True,
                  tp_sell_hit_enabled=True,
                  exec_price_policy_enabled=False)
        t0941 = T0
        # 09:34 price 8.55 > frozen -7% line 8.5281: no window entry.
        c0940 = _ctx(last_price=8.55, protective_cost=9.17,
                     position_cost=9.8284, hhmm="09:34")
        self.assertIsNone(lex.rule_stop_loss(lex.PARAMS, c0940))
        # 09:41 stale snapshot 8.47 has a pre-existing window; fresh 8.54
        # recovers above the line -> veto, clear window, place nothing.
        # 预置既有确认窗：陈旧快照 8.47 已入窗，待 fresh 8.54 复核否决。
        mod._STATE["sell_lines"] = {(DAY, SYM, "stop_loss"): 8.5281}
        mod._STATE["sell_obs_day"] = DAY
        mod._STATE["sell_obs"] = {
            (DAY, SYM, "stop_loss"): {
                "since": t0941 - 400, "rounds": 6, "low": 8.46,
                "why": "pending", "line": 8.5281,
                "first_hit_at": t0941 - 400}}
        c0941 = _ctx(last_price=8.47, protective_cost=9.17,
                     position_cost=9.8284, hhmm="09:41", bid1=8.46)
        summary = {"placed": [], "skipped": [], "below_cost": []}
        now_ts = t0941
        signals, sell_hit, seen, bull, line_now = mod._run_round_sell_ladder(
            SYM, c0941, DAY, now_ts, 8.47, summary, None)
        self.assertTrue(sell_hit)
        self.assertEqual(len(signals), 1)
        placed = []
        self.patch(mod, "_place",
                   lambda ci, s: (placed.append(dict(s)) or True, "ok"))
        self.patch(mod, "_clamp_sell_price",
                   lambda *a, **k: (float(a[2]), "tick_prev"))
        fresh = FakeContext(ticks={
            SYM: _raw_tick(8.54, bid=8.53, prev_close=9.5)})
        summary2 = {"placed": [], "skipped": []}
        mod._run_round_sell_order(fresh, SYM, c0941, signals[0][0],
                                  DAY, summary2, line_now)
        self.assertEqual(placed, [])
        self.assertTrue(any("PROTECTIVE_FRESH_CHECK v=1" in x for x in self.logs))
        self.assertTrue(any("protective_fresh_veto" in x for x in self.logs))
        self.assertTrue(any(r.get("reason") == "protective_fresh_veto_recovered"
                            for r in summary2["skipped"]), summary2)
        self.assertNotIn((DAY, SYM, "stop_loss"), mod._STATE["sell_obs"])

    def test_logs_ascii_no_credentials(self):
        self.setp(protective_cost_freeze_enabled=True,
                  protective_waterline_enabled=True)
        mod._protective_cost_log(DAY, SYM, {"cost": 9.8284, "qty": 1100},
                                 9.17, "tp_plan")
        mod._protective_cost_log(DAY, SYM, {}, None, "none")
        cctx = _ctx(last_price=8.47, protective_cost=9.17,
                    position_cost=9.17)
        mod._fresh_protective_verify(FakeContext(ticks={}), SYM, _sig(),
                                     cctx, DAY, 8.39)
        # Waterline line via sell ladder.
        # 强制水位否决路径：抬高止损/减仓比率并关闭自适应与探针守卫。
        self.setp(stop_loss_ratio=1.05, reduce_position_ratio=1.05,
                  stop_loss_adaptive_enabled=False,
                  stop_loss_probe_guard_enabled=False)
        c2 = _ctx(last_price=9.20, protective_cost=9.17,
                  position_cost=9.17)
        summary = {"placed": [], "skipped": [], "below_cost": []}
        mod._run_round_sell_ladder(SYM, c2, DAY, T0, 9.20, summary, None)
        joined = "\n".join(self.logs)
        for prefix in ("PROTECTIVE_COST v=1", "PROTECTIVE_WATERLINE v=1",
                       "PROTECTIVE_FRESH_CHECK v=1"):
            self.assertIn(prefix, joined)
        self.assertTrue(all(ord(ch) < 128 for ch in joined))
        for token in ("token=", "account=", "password"):
            self.assertNotIn(token, joined.lower())
        cost_line = next(x for x in self.logs
                         if "PROTECTIVE_COST v=1" in x)
        for field in ("day=", "at=", "sym=", "src=", "raw=", "cost=", "qty="):
            self.assertIn(field, cost_line)
        fresh_line = next(x for x in self.logs
                          if "PROTECTIVE_FRESH_CHECK v=1" in x)
        for field in ("day=", "at=", "sym=", "leg=", "snap=", "fresh=",
                      "cost=", "line=", "result=", "reason="):
            self.assertIn(field, fresh_line)
        self.assertIn("fresh=-", fresh_line)


# 高频通道测试：双 timer、分片泵、命名空间隔离与锚点不变。
class ChannelTest(_Base):
    def _setup_channel(self):
        self.setp(held_protect_channel_enabled=True,
                  held_protect_poll_interval_sec=2.0,
                  poll_interval_sec=5,
                  full_scan_batch_symbols=120,
                  full_scan_slices_per_tick=1,
                  session_windows=[["09:30", "11:30"], ["13:00", "14:52"]],
                  protective_fresh_recheck_enabled=False,
                  sell_price_refresh_enabled=False,
                  tp_sell_hit_enabled=False)
        self.setp(protective_waterline_enabled=False,
                  protective_cost_freeze_enabled=True)
        self.patch(mod, "now_cn", lambda: MOMENT)
        mod._STATE["last_round"] = 0.0
        mod._STATE["last_protect_round"] = 0.0
        mod._STATE["round_in_flight"] = False
        mod._STATE["full_scan_job"] = None

    # 默认双通道：2s 持仓保护与 5s 全市场分片各自按节拍触发。
    def test_handlebar_default_runs_both_channels(self):
        self._setup_channel()
        calls = []
        self.patch(mod, "run_held_protection_round",
                   lambda ci, m: (calls.append("held") or {"placed": [], "skipped": []}))
        self.patch(mod, "_full_scan_pump",
                   lambda ci, m: (calls.append("full") or {"placed": [], "skipped": []}))
        self.patch(mod, "_log_round_summary", lambda s: None)
        self.patch(mod, "_pump_legacy_downloads", lambda *a, **k: None)
        clock = {"t": T0}
        self.patch(mod, "_now_ts", lambda: clock["t"])
        mod._STATE["last_protect_round"] = clock["t"]
        mod._STATE["last_round"] = clock["t"]
        mod.handlebar(FakeContext())
        self.assertEqual(calls, [])
        clock["t"] += 2
        mod.handlebar(FakeContext())
        self.assertEqual(calls, ["held"])
        clock["t"] += 1
        mod.handlebar(FakeContext())
        self.assertEqual(calls, ["held"])
        clock["t"] += 2
        mod.handlebar(FakeContext())
        self.assertEqual(calls, ["held", "held", "full"])
        clock["t"] += 2
        mod.handlebar(FakeContext())
        self.assertEqual(calls, ["held", "held", "full", "held"])
        clock["t"] += 1
        mod.handlebar(FakeContext())
        self.assertEqual(calls, ["held", "held", "full", "held"])

    # 回滚锁：通道开关关闭时只走旧的单轮 run_round 节拍。
    def test_handlebar_rollback_single_round(self):
        self._setup_channel()
        mod.PARAMS["held_protect_channel_enabled"] = False
        calls = []
        self.patch(mod, "run_round",
                   lambda ci, m: (calls.append("round") or {"placed": [], "skipped": []}))
        self.patch(mod, "run_held_protection_round",
                   lambda ci, m: (calls.append("held") or {}))
        self.patch(mod, "_full_scan_pump",
                   lambda ci, m: (calls.append("full") or {}))
        self.patch(mod, "_log_round_summary", lambda s: None)
        clock = {"t": T0}
        self.patch(mod, "_now_ts", lambda: clock["t"])
        mod._STATE["last_round"] = T0
        mod.handlebar(FakeContext())
        self.assertEqual(calls, [])
        clock["t"] += 5
        mod.handlebar(FakeContext())
        self.assertEqual(calls, ["round"])
        clock["t"] += 4
        mod.handlebar(FakeContext())
        self.assertEqual(calls, ["round"])
        clock["t"] += 1
        mod.handlebar(FakeContext())
        self.assertEqual(calls, ["round", "round"])

    def test_handlebar_non_reentrant_and_swallows(self):
        self._setup_channel()
        calls = []
        self.patch(mod, "_log_round_summary", lambda s: None)
        self.patch(mod, "_pump_legacy_downloads", lambda *a, **k: None)
        clock = {"t": T0}
        self.patch(mod, "_now_ts", lambda: clock["t"])

        def bad_held(ci, m):
            calls.append("held")
            raise RuntimeError("held boom")

        def bad_full(ci, m):
            calls.append("full")
            raise RuntimeError("full boom")

        self.patch(mod, "run_held_protection_round", bad_held)
        self.patch(mod, "_full_scan_pump", bad_full)
        mod._STATE["last_protect_round"] = T0
        mod._STATE["last_round"] = T0
        clock["t"] = T0 + 5
        mod.handlebar(FakeContext())
        self.assertEqual(calls, ["held", "full"])
        self.assertTrue(any("held boom" in x for x in self.logs))
        self.assertTrue(any("full boom" in x for x in self.logs))
        # In-flight guard: neither channel runs while the previous round holds.
        calls.clear()
        mod._STATE["round_in_flight"] = True
        clock["t"] += 10
        mod.handlebar(FakeContext())
        self.assertEqual(calls, [])

    # 夹具：打桩一轮所需边界，隔离柜台/上下文/下单与状态。
    def _stub_round_boundaries(self, held_positions, symbols=None, now_ts=T0,
                               last_price=8.40, cost=9.17, line=8.5281):
        self.setp(protective_waterline_enabled=False,
                  protective_cost_freeze_enabled=True,
                  protective_fresh_recheck_enabled=False,
                  sell_price_refresh_enabled=False,
                  tp_sell_hit_enabled=False,
                  exec_price_policy_enabled=False,
                  sell_confirm_monotonic_enabled=True,
                  sell_confirm_window_min_stop_loss=0,
                  signal_codes={"stop_loss": "SL", "reduce_position": "RD",
                                "take_profit": "TP",
                                "take_profit_clear": "TT"},
                  lot_size=100,
                  tp_plan={},
                  session_windows=[["09:30", "11:30"], ["13:00", "14:52"]],
                  closed_days=[],
                  non_trading_weekdays=[5, 6])
        self.patch(mod, "_now_ts", lambda: now_ts)
        self.patch(mod, "_live_orders", lambda: ([], True))
        self.patch(mod, "_positions", lambda: copy.deepcopy(held_positions))
        self.patch(mod, "_cash", lambda: 100000.0)
        self.patch(mod, "_account_total_asset", lambda: 100000.0)
        self.patch(mod, "_run_round_risk_prepare",
                   lambda pos, total, cash, moment, summary: (
                       cash, [], DAY, 0.0, True, None, False,
                       len([1 for r in (pos or {}).values()
                            if (r or {}).get("qty", 0) > 0])))
        self.patch(mod, "_run_round_restore_obs", lambda *a, **k: None)
        self.patch(mod, "_sell_obs_snapshot_emit", lambda *a, **k: None)
        self.patch(mod, "_batch_ticks", lambda *a, **k: None)
        self.patch(mod, "_run_round_ctx_prep", self._ctx_prep)
        self.patch(mod, "_run_round_sell_ladder", self._sell_ladder)
        self.patch(mod, "_run_round_after_signals", lambda *a, **k: None)
        self.patch(mod, "rule_no_new_order_window", lambda p, c: (True, ""))
        self.patch(mod, "rule_ops_frequency_ok", lambda p, c: True)
        self.patch(mod, "rule_fillable", lambda p, c, side: (True, ""))
        self.patch(mod, "_clamp_sell_price",
                   lambda ci, sym, px, ctx: (float(px), "tick_prev"))
        self.patch(mod, "_place", self._place)
        self.placed = []
        self.ctx_calls = []
        self.held_positions = held_positions
        self.symbols = symbols or list(held_positions.keys())
        mod._STATE["sent"] = set()
        mod._STATE["sell_obs"] = {}
        mod._STATE["sell_obs_day"] = DAY
        mod._STATE["sell_lines"] = {}
        mod._STATE["round_observations"] = []

    def _ctx_prep(self, ContextInfo, symbol, moment, orders, positions, cash, day):
        self.ctx_calls.append(symbol)
        c = {"symbol": symbol, "day": day, "last_price": 8.40,
             "prev_close": 9.5, "position_qty": 1100,
             "can_use_qty": 1100, "position_cost": 9.17,
             "protective_cost": 9.17, "bid1": 8.39, "ask1": 8.41,
             "hhmm": "10:30", "trading_day": True}
        return c, None, T0

    def _sell_ladder(self, symbol, ctx, day, now_ts, last, summary, bull):
        line = 8.5281
        mod._STATE["sell_lines"][(day, symbol, "stop_loss")] = line
        sig = _sig(kind="stop_loss", short="SL600721", price=8.40, qty=1100)
        sig["symbol"] = symbol
        sig["short_code"] = "SL" + symbol.split(".")[0]
        return [(sig, "live")], True, {"stop_loss"}, None, line

    def _place(self, ContextInfo, signal):
        self.placed.append(dict(signal))
        return True, "ok"

    # 仅持仓：保护轮只取持仓票，禁买/做 T/收尾全轮。
    def test_held_round_only_fetches_held_symbols(self):
        self._setup_channel()
        held = {"600721.SH": {"qty": 1100, "cost": 9.8284},
                "000001.SZ": {"qty": 500, "cost": 10.0}}
        others = ["%06d.SZ" % i for i in range(3, 1001)]
        self._stub_round_boundaries(held, symbols=list(held) + others)
        batch_calls = []
        self.patch(mod, "_batch_ticks",
                   lambda ci, syms, pos, namespace="full", slice_tag=None: batch_calls.append(
                       (list(syms), list((pos or {}).keys()), namespace)))
        forbidden = []
        self.patch(mod, "_run_round_buy_signal",
                   lambda *a, **k: forbidden.append("buy"))
        self.patch(mod, "_run_t", lambda *a, **k: forbidden.append("t"))
        self.patch(mod, "_run_round_finish",
                   lambda *a, **k: forbidden.append("finish"))
        ci = FakeContext()
        summary = mod.run_held_protection_round(ci, MOMENT)
        self.assertEqual(len(batch_calls), 1)
        self.assertEqual(sorted(batch_calls[0][0]), sorted(held.keys()))
        self.assertEqual(sorted(batch_calls[0][1]), sorted(held.keys()))
        self.assertEqual(batch_calls[0][2], "held")
        self.assertEqual(sorted(self.ctx_calls), sorted(held.keys()))
        self.assertEqual(forbidden, [])
        self.assertEqual(len(self.placed), 2, summary)
        self.assertTrue(any("held_protect_round" in x for x in self.logs))

    def test_held_round_places_protective_sell_once_with_full_scan(self):
        self._setup_channel()
        held = {SYM: {"qty": 1100, "cost": 9.8284}}
        self._stub_round_boundaries(held, symbols=[SYM])
        # Reverse order: full scan first, then held round. Both share sent.
        # 组装最小轮次上下文：供分片泵与持仓保护轮共享同一套桩。
        J = {"ContextInfo": FakeContext(), "moment": MOMENT,
             "summary": mod._new_round_summary(), "orders": [], "positions": held,
             "cash": 100000.0, "cash_raw": 100000.0, "deals": [],
             "day": DAY, "day_loss": 0.0, "loss_ok": True,
             "day_loss_limit": None, "emergency": False, "total": 100000.0,
             "held_symbols": 1, "pending_rows": [], "counter_codes": set(),
             "symbols": [SYM], "sell_only_set": set(), "deferred_buys": [],
             "now_ts": T0, "rank_on": False, "ns_macd_budget": {"used": 0},
             "mmacd_obs_budget": None, "buy_rec_round": {}}
        self.patch(mod, "_run_round_prepare",
                   lambda ci, moment, summary: dict(J, summary=summary))
        self.patch(mod, "_run_round_finish", lambda *a, **k: None)
        self.patch(mod, "_pump_legacy_downloads", lambda *a, **k: None)
        mod._full_scan_pump(FakeContext(), MOMENT)
        self.assertEqual(len(self.placed), 1, self.logs)
        mod.run_held_protection_round(FakeContext(), MOMENT)
        self.assertEqual(len(self.placed), 1, self.logs)
        # Forward order: held first, then full slice; still one order.
        mod._STATE["sent"] = set()
        self.placed = []
        mod.run_held_protection_round(FakeContext(), MOMENT)
        self.assertEqual(len(self.placed), 1, self.logs)
        mod._full_scan_pump(FakeContext(), MOMENT)
        self.assertEqual(len(self.placed), 1, self.logs)

    def test_held_round_obs_snapshot_and_log(self):
        self._setup_channel()
        held = {SYM: {"qty": 1100, "cost": 9.8284}}
        self._stub_round_boundaries(held, symbols=[SYM])
        emit = []
        self.patch(mod, "_sell_obs_snapshot_emit",
                   lambda day, now: emit.append((day, now)))
        mod.run_held_protection_round(FakeContext(), MOMENT)
        self.assertGreaterEqual(len(emit), 1)
        self.assertTrue(any("held_protect_round" in x for x in self.logs))

    # 分片泵：按 120/片推进全市场，跑完清理任务并调用收尾。
    def test_full_scan_slices_and_completion(self):
        self._setup_channel()
        syms = ["%06d.SZ" % i for i in range(1, 251)]
        calls = []
        batches = []
        finished = []
        J = {"ContextInfo": FakeContext(), "moment": MOMENT,
             "summary": mod._new_round_summary(), "orders": [], "positions": {},
             "cash": 100000.0, "cash_raw": 100000.0, "deals": [],
             "day": DAY, "day_loss": 0.0, "loss_ok": True,
             "day_loss_limit": None, "emergency": False, "total": 100000.0,
             "held_symbols": 0, "pending_rows": [], "counter_codes": set(),
             "symbols": syms, "sell_only_set": set(), "deferred_buys": [],
             "now_ts": T0, "rank_on": False, "ns_macd_budget": {"used": 0},
             "mmacd_obs_budget": None, "buy_rec_round": {}}
        self.patch(mod, "_run_round_prepare",
                   lambda ci, moment, summary: dict(J, summary=summary))
        self.patch(mod, "_run_round_one_symbol",
                   lambda jj, sym, positions=None: calls.append(sym))
        self.patch(mod, "_run_round_finish",
                   lambda ci, jj, moment: finished.append(list(calls)))
        self.patch(mod, "_batch_ticks",
                   lambda ci, chunk, pos, namespace="full", slice_tag=None: batches.append(
                       (list(chunk), namespace, slice_tag)))
        for _ in range(3):
            mod._full_scan_pump(FakeContext(), MOMENT)
        self.assertEqual([len(b[0]) for b in batches], [120, 120, 10])
        self.assertEqual(calls, syms)
        self.assertEqual(len(finished), 1)
        self.assertEqual(len(finished[0]), 250)
        self.assertIsNone(mod._STATE.get("full_scan_job"))

    # 跨日：旧日分片任务丢弃并从符号表头部重新开始。
    def test_full_scan_day_rollover_discards_job(self):
        self._setup_channel()
        day1 = MOMENT
        day2 = MOMENT + timedelta(days=1)
        syms = ["%06d.SZ" % i for i in range(1, 121)]
        calls = []
        J = {"ContextInfo": FakeContext(), "moment": day1,
             "summary": mod._new_round_summary(), "orders": [], "positions": {},
             "cash": 100000.0, "cash_raw": 100000.0, "deals": [],
             "day": "20261229", "day_loss": 0.0, "loss_ok": True,
             "day_loss_limit": None, "emergency": False, "total": 100000.0,
             "held_symbols": 0, "pending_rows": [], "counter_codes": set(),
             "symbols": syms, "sell_only_set": set(), "deferred_buys": [],
             "now_ts": T0, "rank_on": False, "ns_macd_budget": {"used": 0},
             "mmacd_obs_budget": None, "buy_rec_round": {}}
        prepares = []

        def prepare(ci, moment, summary):
            prepares.append(moment)
            return dict(J, moment=moment, summary=summary,
                        day=mod.day_key(moment))

        self.patch(mod, "_run_round_prepare", prepare)
        self.patch(mod, "_run_round_one_symbol",
                   lambda jj, sym, positions=None: calls.append(sym))
        self.patch(mod, "_run_round_finish", lambda *a, **k: None)
        self.patch(mod, "_batch_ticks", lambda *a, **k: None)
        mod._full_scan_pump(FakeContext(), day1)
        self.assertEqual(len(prepares), 1)
        self.assertEqual(len(calls), 120)
        calls.clear()
        # Next day: old job discarded and symbols restart from index 0.
        mod._full_scan_pump(FakeContext(), day2)
        self.assertEqual(len(prepares), 2)
        self.assertEqual(calls[0], syms[0])
        self.assertEqual(len(calls), 120)

    # 兼容锚：run_round 仍两参，且保持单轮遍历全符号表。
    def test_run_round_signature_and_full_loop_preserved(self):
        sig = inspect.signature(mod.run_round)
        self.assertEqual(list(sig.parameters.keys()),
                         ["ContextInfo", "moment"])
        self._setup_channel()
        syms = ["600721.SH", "000001.SZ"]
        calls = []
        J = {"ContextInfo": FakeContext(), "moment": MOMENT,
             "summary": mod._new_round_summary(), "orders": [], "positions": {},
             "cash": 100000.0, "cash_raw": 100000.0, "deals": [],
             "day": DAY, "day_loss": 0.0, "loss_ok": True,
             "day_loss_limit": None, "emergency": False, "total": 100000.0,
             "held_symbols": 0, "pending_rows": [], "counter_codes": set(),
             "symbols": syms, "sell_only_set": set(), "deferred_buys": [],
             "now_ts": T0, "rank_on": False, "ns_macd_budget": {"used": 0},
             "mmacd_obs_budget": None, "buy_rec_round": {}}
        self.patch(mod, "_run_round_prepare",
                   lambda ci, moment, summary: dict(J, summary=summary))
        self.patch(mod, "_batch_ticks", lambda *a, **k: None)
        self.patch(mod, "_run_round_one_symbol",
                   lambda jj, sym, positions=None: calls.append(sym))
        self.patch(mod, "_run_round_finish", lambda *a, **k: None)
        out = mod.run_round(FakeContext(), MOMENT)
        self.assertEqual(calls, syms)
        self.assertIsInstance(out, dict)
        self.assertIn("placed", out)

    def test_tick_namespace_isolation(self):
        self.setp(protective_held_fresh_tick_enabled=True)
        mod._STATE["round_moment"] = MOMENT
        ci = FakeContext(ticks={
            "600721.SH": _raw_tick(8.47, bid=8.46),
            "000001.SZ": _raw_tick(10.0, bid=9.99)})
        mod._STATE["round_tick_ns"] = "full"
        mod._batch_ticks(ci, ["600721.SH"], {}, namespace="full")
        self.assertIn("tick_snapshot", mod._STATE)
        mod._batch_ticks(ci, ["000001.SZ"], {}, namespace="held")
        self.assertIn("tick_snapshot_held", mod._STATE)
        # Full namespace kept 600721 only; held added 000001 without clearing it.
        self.assertEqual(list(mod._STATE["tick_snapshot"].keys()), ["600721.SH"])
        self.assertEqual(list(mod._STATE["tick_snapshot_held"].keys()), ["000001.SZ"])
        mod._STATE["round_tick_ns"] = "full"
        self.assertAlmostEqual(
            mod._tick_of(ci, "600721.SH")["last_price"], 8.47)
        mod._STATE["round_tick_ns"] = "held"
        self.assertAlmostEqual(
            mod._tick_of(ci, "000001.SZ")["last_price"], 10.0)
        # Held fresh refresh only touches the held namespace.
        fresh = FakeContext(ticks={"000001.SZ": _raw_tick(10.5, bid=10.49)})
        positions = {"000001.SZ": {"qty": 100}}
        mod._held_fresh_tick_refresh(fresh, "000001.SZ", positions)
        self.assertAlmostEqual(
            mod._STATE["tick_snapshot_held"]["000001.SZ"]["last_price"], 10.5)
        self.assertAlmostEqual(
            mod._STATE["tick_snapshot"]["600721.SH"]["last_price"], 8.47)
        self.assertEqual(mod._STATE["tick_snapshot"]["600721.SH"]["bid1"], 8.46)

    def test_confirm_sell_six_params_five_calls_anchor(self):
        src = open(_SRC_PATH, encoding="utf-8").read()
        self.assertEqual(src.count("_confirm_sell("), 6)
        self.assertEqual(
            src.count("_confirm_sell(day, symbol, kind, now_ts, last, rebound=False)"),
            1)
        self.assertIn(
            "def _confirm_sell(day, symbol, kind, now, last, rebound=True):",
            src)

    def test_no_sleep_in_channel(self):
        src = open(_SRC_PATH, encoding="utf-8").read()
        tree = ast.parse(src)
        wanted = {"handlebar", "run_held_protection_round",
                  "_full_scan_pump", "_batch_ticks"}
        found = {}
        for node in tree.body:
            if isinstance(node, ast.FunctionDef) and node.name in wanted:
                found[node.name] = ast.get_source_segment(src, node) or ""
        self.assertEqual(sorted(found), sorted(wanted))
        for name, body in found.items():
            self.assertNotIn("sleep(", body, name)


class LegacyRemovalTest(_Base):
    def _files(self):
        lex_src = open(os.path.join(GATEWAY, "local_executor.py"),
                       encoding="utf-8").read()
        strat_src = open(_SRC_PATH, encoding="utf-8").read()
        hot_src = open(os.path.join(REPO, "scripts",
                                    "carrier_hot_reload_gz.py"),
                       encoding="utf-8").read()
        return lex_src, strat_src, hot_src

    def test_legacy_removed_from_executor_and_strategy(self):
        lex_src, strat_src, _ = self._files()
        for token in ("_legacy_position", "_legacy_bare",
                      "legacy_position_codes"):
            self.assertNotIn(token, lex_src)
            self.assertNotIn(token, strat_src)
        self.assertFalse(hasattr(lex, "_legacy_position"))
        self.assertFalse(hasattr(mod, "_legacy_position"))

    def test_hot_reload_no_legacy_symbols(self):
        _, _, hot_src = self._files()
        for token in ("LEGACY_BINDINGS_PATH", "update_legacy_bindings",
                      "_legacy_bootstrap", "legacy_position_codes"):
            self.assertNotIn(token, hot_src)
        lines = hot_src.splitlines()
        start = next(i for i, line in enumerate(lines)
                     if line.startswith("RUNTIME_PARAM_KEYS = "))
        end = next(i for i in range(start, len(lines))
                   if lines[i].strip() == "))")
        block = "\n".join(lines[start:end + 1])
        self.assertIn('"sell_obs_snapshot"', block)
        self.assertIn('"t_anchor_book"', block)
        self.assertNotIn("legacy_position_codes", block)

    # 老仓负锁：旧参数键不改变成本取值/止损线/信号结果。
    def test_legacy_params_ignored(self):
        self.setp(protective_cost_freeze_enabled=True,
                  protective_waterline_enabled=True,
                  stop_loss_ratio=1.05, reduce_position_ratio=1.05,
                  stop_loss_adaptive_enabled=False,
                  stop_loss_probe_guard_enabled=False)
        stale = dict(lex.PARAMS, legacy_position_codes=["600721.SH"])
        c1 = _ctx(last_price=9.20, protective_cost=9.17,
                  position_cost=9.8284,
                  legacy_position_codes=["600721.SH"])
        c2 = _ctx(last_price=9.20, protective_cost=9.17,
                  position_cost=9.8284)
        self.assertAlmostEqual(
            lex._protective_cost(stale, c1), 9.17)
        self.assertIsNone(lex.rule_stop_loss(stale, c1))
        self.assertEqual(c1.get("_waterline_reason"), "above_water")
        self.assertEqual(lex._stop_loss_lines(stale, c1),
                         lex._stop_loss_lines(dict(lex.PARAMS), c2))

    def test_legacy_binding_file_untouched(self):
        opened = []
        real_open = builtins.open

        def spy(path, *a, **k):
            opened.append(str(path))
            return real_open(path, *a, **k)

        with mock.patch.object(builtins, "open", side_effect=spy):
            mod._protective_cost_of(SYM, DAY, {"cost": 9.17, "qty": 100}, {})
            cctx = _ctx(last_price=9.20, protective_cost=9.17,
                        position_cost=9.17)
            lex._protective_waterline_veto(
                dict(lex.PARAMS, stop_loss_ratio=1.05),
                cctx, 9.17, 9.20, 9.17 * 1.05)
        self.assertFalse(any("legacy_position_bindings.json" in p
                             for p in opened), opened)


# 诊断上报契约：固定 ASCII 日志前缀与 cursor-only 上报字段。
class DiagUplinkContractTest(_Base):
    def test_strategy_logs_fixed_ascii_protective_lines(self):
        self.setp(protective_cost_freeze_enabled=True)
        mod._protective_cost_log(DAY, SYM, {"cost": 9.8284, "qty": 1100},
                                 9.17, "tp_plan")
        cctx = _ctx(last_price=8.47, protective_cost=9.17,
                    position_cost=9.17)
        mod._fresh_protective_verify(FakeContext(ticks={}), SYM, _sig(),
                                     cctx, DAY, 8.39)
        line = self.logs[0]
        self.assertTrue(line.startswith(
            "PROTECTIVE_COST v=1 day=20261229 at="))
        self.assertIn(" sym=600721.SH src=tp_plan raw=9.8284 cost=9.1700 qty=1100",
                      line)
        fresh = self.logs[1]
        self.assertTrue(fresh.startswith(
            "PROTECTIVE_FRESH_CHECK v=1 day=20261229 at="))
        self.assertIn(" sym=600721.SH leg=stop_loss", fresh)
        self.assertIn(" fresh=-", fresh)
        self.assertTrue(all(ord(c) < 128 for c in "\n".join(self.logs)))

    # 上报契约：report_fields 中 protective_diag 仅用 protective_rows。
    def test_report_uplink_protective_diag_roundtrip_contract(self):
        up_src = open(os.path.join(GATEWAY, "report_uplink.py"),
                      encoding="utf-8").read()
        for token in ('PROTECTIVE_DIAG_TYPE = "protective_diag"',
                      'PROTECTIVE_DIAG_CURSOR_NAME = "protective_diag_log_state.json"',
                      'PROTECTIVE_DIAG_MAX_ROWS = 32',
                      'if not types or PROTECTIVE_DIAG_TYPE in types:'):
            self.assertIn(token, up_src)
        self.assertNotIn("PROTECTIVE_DIAG_OUTBOX", up_src)
        self.assertNotIn("protective_diag_outbox", up_src.lower())
        for line in up_src.splitlines():
            if line.startswith("FORCE_REPOST_TYPES =") or line.startswith("HOT_TYPES ="):
                self.assertNotIn("protective_diag", line)
        raw = json.loads(open(os.path.join(
            GATEWAY, "contract", "report_fields.json"), encoding="utf-8").read())
        consumed = raw.get("consumed_by_event", {}).get("protective_diag")
        self.assertIsNotNone(consumed)
        self.assertIn("protective_rows", consumed)
        self.assertNotIn("rows", consumed)
        self.assertIn("protective_rows", raw.get("report_event_fields", []))
        emitted = raw.get("report_uplink_emitted_fields", {}).get("protective_diag")
        self.assertIn("protective_rows", emitted or [])
        self.assertIn("version", emitted or [])

    def test_report_uplink_legacy_events_unchanged(self):
        up_src = open(os.path.join(GATEWAY, "report_uplink.py"),
                      encoding="utf-8").read()
        for event in ("positions", "account", "order", "trade", "diagnostic",
                      "sell_obs_snapshot", "rule_shadow_hits"):
            self.assertIn(event, up_src)
        self.assertNotIn("protective_diag", next(
            line for line in up_src.splitlines()
            if line.startswith("HOT_TYPES =")))
        self.assertNotIn("protective_diag", next(
            line for line in up_src.splitlines()
            if line.startswith("FORCE_REPOST_TYPES =")))


if __name__ == "__main__":
    unittest.main()
