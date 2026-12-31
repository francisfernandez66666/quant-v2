# test_limit_down_guard_20261228.py -- limit-down seal sell guard +
# unseal observation-window reset + shadow-only stronger thresholds.
import copy
import datetime
import importlib.util
import io
import os
import sys
import unittest
from contextlib import redirect_stdout

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
sys.path.insert(0, GATEWAY)

import local_executor as lex  # noqa: E402

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_limit_down_20261228",
    os.path.join(GATEWAY, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)

# Shared-code names normally injected by scripts/build_local_executor.py.
mod.normalize_tick = lex.normalize_tick
mod.day_key = lex.day_key
mod.now_cn = lex.now_cn
mod.build_remark = lex.build_remark
mod.rule_is_trading_day = lex.rule_is_trading_day
mod.rule_window_hit = lex.rule_window_hit
mod._protective_mode = lex._protective_mode
mod._tp_order_price = lex._tp_order_price


def _raw_tick(last=5.0, bid=5.0, ask=5.0, bvol=100.0, avol=5000.0,
              amount=1000000.0, t=1700000000):
    raw = {"lastPrice": last, "lastClose": 5.5, "open": 5.2, "high": 5.3,
           "low": 5.0, "volume": 100000, "amount": amount, "time": t}
    if bid is not None:
        raw["bidPrice"] = [bid]
    if ask is not None:
        raw["askPrice"] = [ask]
    if bvol is not None:
        raw["bidVol"] = [bvol]
    if avol is not None:
        raw["askVol"] = [avol]
    return raw


class FakeCtx(object):
    def __init__(self, ticks=None, detail=None, fail=False):
        self.ticks = ticks or {}
        self.detail = detail
        self.fail = fail

    def get_full_tick(self, codes):
        if self.fail:
            raise RuntimeError("fresh tick failed")
        out = {}
        for code in codes:
            if code in self.ticks:
                out[code] = self.ticks[code]
        return out

    def get_instrument_detail(self, code):
        return self.detail


def _detail(down=5.0, up=5.5):
    return {"DownStopPrice": down, "UpStopPrice": up,
            "InstrumentName": "TEST"}


# 构造默认策略运行态，保证每条用例从干净 _STATE 出发，不继承前例封板状态。
def _base_state():
    return {
        "acct": "ACC", "acct_ok": True, "acct_type": "STOCK",
        "ops": [], "sent": set(), "warned": {}, "sell_obs": {},
        "sell_obs_day": "", "sell_obs_counters": {}, "sell_lines": {},
        "sell_obs_snap_body": "", "sell_obs_snap_at": 0.0,
        "sell_obs_snap_emitted": False, "sell_obs_restore_day": "",
        "sell_obs_restore_fail_seen": set(), "warned": {},
        "tp_place": {}, "tp_place_clear": {}, "short_side": {},
        "stop_fired": set(), "tp_fired": set(), "t_sealed": {},
        "buy_seen": {}, "buy_seen_day": "", "buy_intent": {},
        "live": {"day": "20261228", "at": 0.0, "shorts": set(),
                 "sides": {}, "sell_syms": set(), "buy_syms": set(),
                 "priced": 0},
        "board_day": "", "board_meta": {}, "open_buys": {},
        "open_buys_day": "", "buy_tries": {}, "buy_tries_day": "",
        "limit_down_seal": {}, "limit_down_seal_day": "",
        "limit_down_shadow": {"day": "", "eval": 0, "sealed": 0,
                              "strong": 0, "unsealed": 0},
    }


# 构造最小 PARAMS 并允许逐键覆盖，隔离静态参数漂移对守卫判定的影响。
def _base_params(**over):
    p = {
        "closed_days": [], "session_windows": [["09:30", "11:30"],
                                               ["13:00", "14:52"]],
        "op_type_buy": 23, "op_type_sell": 24, "price_type_limit": 11,
        "order_type": 1101, "signal_price_exact_enabled": False,
        "tp_requote_code": "TPR", "lot_size": 100,
        "sell_price_refresh_enabled": False,
        "exec_price_policy_enabled": False,
        "sell_confirm_window_min": 5.0,
        "sell_confirm_rebound_pct": 0.0,
        "sell_confirm_close_reserve_min": 0.0,
        "signal_codes": {"stop_loss": "SL", "reduce_position": "RD",
                         "take_profit": "TP",
                         "take_profit_clear": "TT"},
        "live_rules": {"qmt": {"risk_gate": {"limit_down_block_sell": True}}},
        "precalc": {},
    }
    p.update(over)
    return p


class LimitDownBase(unittest.TestCase):
    def setUp(self):
        self.saved_params = copy.deepcopy(mod.PARAMS)
        self.saved_state = copy.deepcopy(mod._STATE)
        self.saved_log = mod._log
        self.saved_attrs = {}
        self.logs = []
        mod._log = lambda msg: self.logs.append(str(msg))
        mod.PARAMS.clear()
        mod.PARAMS.update(_base_params())
        mod._STATE.clear()
        mod._STATE.update(_base_state())

    def tearDown(self):
        mod._log = self.saved_log
        mod.PARAMS.clear()
        mod.PARAMS.update(self.saved_params)
        mod._STATE.clear()
        mod._STATE.update(self.saved_state)
        for name, val in self.saved_attrs.items():
            if val is None:
                try:
                    delattr(mod, name)
                except AttributeError:
                    pass
            else:
                setattr(mod, name, val)


class TruthTableTest(LimitDownBase):
    def test_sealed_and_open_table(self):
        P = mod.PARAMS
        # sealed: last=down, ask at floor, weak/no bids, wall bigger
        s, r = mod._limit_down_sealed_of(P, {
            "last_price": 5.0, "bid1": None, "ask1": 5.0,
            "bid_vol": 0.0, "ask_vol": 5000.0}, 5.0, "sell")
        self.assertEqual((s, r), ("sealed", "floor_locked"))
        s, r = mod._limit_down_sealed_of(P, {
            "last_price": 5.0, "bid1": 5.0, "ask1": 5.0,
            "bid_vol": 100.0, "ask_vol": 5000.0}, 5.0, "sell")
        self.assertEqual((s, r), ("sealed", "floor_locked"))
        # bid above floor -> open
        s, r = mod._limit_down_sealed_of(P, {
            "last_price": 5.0, "bid1": 5.01, "ask1": 5.0,
            "bid_vol": 0.0, "ask_vol": 5000.0}, 5.0, "sell")
        self.assertEqual((s, r), ("open", "bid_above_floor"))
        # ask wall withdrawn -> open
        s, r = mod._limit_down_sealed_of(P, {
            "last_price": 5.0, "bid1": 5.0, "ask1": 5.01,
            "bid_vol": 100.0, "ask_vol": 100.0}, 5.0, "sell")
        self.assertEqual((s, r), ("open", "ask_above_floor"))
        # bids absorbing -> open
        s, r = mod._limit_down_sealed_of(P, {
            "last_price": 5.0, "bid1": 5.0, "ask1": 5.0,
            "bid_vol": 5000.0, "ask_vol": 1000.0}, 5.0, "sell")
        self.assertEqual((s, r), ("open", "bids_absorbing"))
        # ask wall zero -> open
        s, r = mod._limit_down_sealed_of(P, {
            "last_price": 5.0, "bid1": 5.0, "ask1": 5.0,
            "bid_vol": 0.0, "ask_vol": 0.0}, 5.0, "sell")
        self.assertEqual((s, r), ("open", "no_ask_queue"))
        # lifted off floor -> open
        s, r = mod._limit_down_sealed_of(P, {
            "last_price": 5.01, "bid1": 5.01, "ask1": 5.02,
            "bid_vol": 100.0, "ask_vol": 1000.0}, 5.0, "sell")
        self.assertEqual((s, r), ("open", "above_floor"))

    # 锁定 unknown=fail-open：盘口缺关键字段时放行卖单并记录一次性告警，不误判封死。
    def test_unknown_fail_open(self):
        P = mod.PARAMS
        good = {"last_price": 5.0, "bid1": 5.0, "ask1": 5.0,
                "bid_vol": 100.0, "ask_vol": 5000.0}
        self.assertEqual(mod._limit_down_sealed_of(P, good, None, "sell"),
                         ("unknown", "no_down"))
        self.assertEqual(mod._limit_down_sealed_of(P, good, 0, "sell"),
                         ("unknown", "no_down"))
        self.assertEqual(mod._limit_down_sealed_of(
            P, dict(good, last_price=None), 5.0, "sell"),
            ("unknown", "no_tick"))
        self.assertEqual(mod._limit_down_sealed_of(
            P, dict(good, bid_vol=None), 5.0, "sell"),
            ("unknown", "no_depth"))
        self.assertEqual(mod._limit_down_sealed_of(
            P, dict(good, ask_vol=float("nan")), 5.0, "sell"),
            ("unknown", "no_depth"))
        self.assertEqual(mod._limit_down_sealed_of(
            P, dict(good, ask1=None), 5.0, "sell"),
            ("unknown", "no_ask"))
        self.assertEqual(mod._limit_down_sealed_of(P, None, 5.0, "sell"),
                         ("unknown", "no_tick"))

    def test_switch_and_side(self):
        src = {"last_price": 5.0, "bid1": 5.0, "ask1": 5.0,
               "bid_vol": 100.0, "ask_vol": 5000.0}
        self.assertEqual(mod._limit_down_sealed_of(mod.PARAMS, src, 5.0, "buy"),
                         ("open", "not_sell"))
        self.assertEqual(mod._limit_down_sealed_of(mod.PARAMS, src, 5.0, "weird"),
                         ("sealed", "floor_locked"))
        # explicit false off
        mod.PARAMS["live_rules"] = {"qmt": {"risk_gate": {
            "limit_down_block_sell": False}}}
        self.assertEqual(mod._limit_down_sealed_of(mod.PARAMS, src, 5.0, "sell"),
                         ("open", "switch_off"))
        self.assertFalse(mod._limit_down_block_sell_enabled(mod.PARAMS))
        # missing key / True / non-bool -> always on
        for live in (None, {}, {"qmt": {}}, {"qmt": {"risk_gate": {}}},
                     {"qmt": {"risk_gate": {"limit_down_block_sell": True}}},
                     {"qmt": {"risk_gate": {"limit_down_block_sell": 0}}},
                     {"qmt": {"risk_gate": {"limit_down_block_sell": "false"}}}):
            mod.PARAMS["live_rules"] = live
            self.assertTrue(mod._limit_down_block_sell_enabled(mod.PARAMS), live)
        self.assertTrue(mod._limit_down_block_sell_enabled({}))
        self.assertTrue(mod._limit_down_block_sell_enabled(None))

    def test_num_or_none_strict(self):
        self.assertIsNone(mod._num_or_none(None))
        self.assertIsNone(mod._num_or_none(True))
        self.assertIsNone(mod._num_or_none(False))
        self.assertIsNone(mod._num_or_none(float("nan")))
        self.assertIsNone(mod._num_or_none(float("inf")))
        self.assertIsNone(mod._num_or_none("5"))
        self.assertEqual(mod._num_or_none(5), 5.0)
        self.assertEqual(mod._num_or_none(0), 0.0)


class ShadowTest(LimitDownBase):
    def test_shadow_metrics_and_missing_fields(self):
        src = {"ask_vol": 10000.0, "bid_vol": 100.0, "amount": 10000000.0,
               "time": 1700000000000.0}
        pre = {"float_shares": 100000000.0}
        sh = mod._limit_down_seal_shadow_of(src, 5.0, pre)
        # ask_vol 10000 lots * 100 * 5.0 = 5,000,000 yuan
        self.assertAlmostEqual(sh["seal_amount_yuan"], 5000000.0)
        self.assertAlmostEqual(sh["seal_float_pct"], 1.0)
        self.assertAlmostEqual(sh["seal_amount_ratio"], 0.5)
        self.assertTrue(sh["strong"])
        self.assertEqual(sh["tick_ts"], 1700000000000.0)
        # missing fields -> None (no fabrication)
        sh2 = mod._limit_down_seal_shadow_of(
            {"ask_vol": 10.0}, 5.0, {})
        self.assertAlmostEqual(sh2["seal_amount_yuan"], 5000.0)
        self.assertIsNone(sh2["seal_float_pct"])
        self.assertIsNone(sh2["seal_amount_ratio"])
        self.assertFalse(sh2["strong"])
        sh3 = mod._limit_down_seal_shadow_of({}, 5.0, None)
        self.assertIsNone(sh3["seal_amount_yuan"])
        self.assertIsNone(sh3["seal_float_pct"])
        self.assertIsNone(sh3["seal_amount_ratio"])

    # 锁定 shadow 仅观测：更强门槛的 shadow 判定绝不改变 live 封板放行/拒绝结论。
    def test_shadow_does_not_change_live_verdict(self):
        src = {"last_price": 5.0, "bid1": 5.0, "ask1": 5.0,
               "bid_vol": 100.0, "ask_vol": 5000.0}
        before = mod._limit_down_sealed_of(mod.PARAMS, src, 5.0, "sell")
        old = (mod._LIMIT_DOWN_SHADOW_SEAL_AMT_YUAN,
               mod._LIMIT_DOWN_SHADOW_FLOAT_PCT,
               mod._LIMIT_DOWN_SHADOW_AMT_RATIO)
        try:
            mod._LIMIT_DOWN_SHADOW_SEAL_AMT_YUAN = 1.0
            mod._LIMIT_DOWN_SHADOW_FLOAT_PCT = 0.0001
            mod._LIMIT_DOWN_SHADOW_AMT_RATIO = 0.0001
            self.assertEqual(
                mod._limit_down_sealed_of(mod.PARAMS, src, 5.0, "sell"),
                before)
            mod._LIMIT_DOWN_SHADOW_SEAL_AMT_YUAN = 1e18
            mod._LIMIT_DOWN_SHADOW_FLOAT_PCT = 100.0
            mod._LIMIT_DOWN_SHADOW_AMT_RATIO = 100.0
            self.assertEqual(
                mod._limit_down_sealed_of(mod.PARAMS, src, 5.0, "sell"),
                before)
        finally:
            (mod._LIMIT_DOWN_SHADOW_SEAL_AMT_YUAN,
             mod._LIMIT_DOWN_SHADOW_FLOAT_PCT,
             mod._LIMIT_DOWN_SHADOW_AMT_RATIO) = old

    # 锁定封死日志带 shadow 字段与计数，便于盘后核对门槛命中率而不改交易行为。
    def test_sealed_log_has_shadow_fields_and_counts(self):
        mod._limit_down_seal_roll("20261228")
        src = {"last_price": 5.0, "bid1": 5.0, "ask1": 5.0,
               "bid_vol": 100.0, "ask_vol": 10000.0, "amount": 10000000.0,
               "time": 1700000000000.0}
        mod._limit_down_note("20261228", "002368.SZ", src, 5.0, "sealed",
                             "floor_locked", 100.0,
                             {"float_shares": 100000000.0})
        self.assertEqual(len(self.logs), 1)
        line = self.logs[0]
        self.assertIn("LIMIT_DOWN_SEALED", line)
        for token in ("seal_amt=5000000.0", "seal_float_pct=1.0",
                      "seal_amt_ratio=0.5", "tick_ts=1700000000000.0",
                      "bvol=100.0", "avol=10000.0"):
            self.assertIn(token, line)
        sh = mod._STATE["limit_down_shadow"]
        self.assertEqual((sh["eval"], sh["sealed"], sh["strong"]), (1, 1, 1))
        # continuous sealed does not re-log; counters still update
        mod._limit_down_note("20261228", "002368.SZ", src, 5.0, "sealed",
                             "floor_locked", 105.0,
                             {"float_shares": 100000000.0})
        self.assertEqual(len(self.logs), 1)
        self.assertEqual(mod._STATE["limit_down_shadow"]["eval"], 2)
        # day rollover resets shadow day counters
        mod._limit_down_note("20261229", "002368.SZ", src, 5.0, "sealed",
                             "floor_locked", 200.0, None)
        self.assertEqual(mod._STATE["limit_down_shadow"]["day"], "20261229")
        self.assertEqual(mod._STATE["limit_down_shadow"]["eval"], 1)

    # 锁定 shadow 异常被吞掉：观测腿故障不影响主封板守卫的 fail-open/拒单语义。
    def test_shadow_exception_swallowed(self):
        old = mod._limit_down_seal_shadow_of
        mod._limit_down_seal_shadow_of = lambda *a: (_ for _ in ()).throw(
            RuntimeError("boom"))
        try:
            mod._limit_down_seal_roll("20261228")
            src = {"last_price": 5.0, "bid1": 5.0, "ask1": 5.0,
                   "bid_vol": 100.0, "ask_vol": 5000.0}
            mod._limit_down_note("20261228", "002368.SZ", src, 5.0, "sealed",
                                 "floor_locked", 100.0, None)
        finally:
            mod._limit_down_seal_shadow_of = old
        self.assertTrue(mod._STATE["limit_down_seal"][
            ("20261228", "002368")]["sealed"])
        self.assertTrue(any("limit_down shadow failed" in x for x in self.logs))


# 锁定开板清全部卖腿旧确认窗：即便 monotonic 确认窗开启，也不残留封板期旧锚。
class NoteResetTest(LimitDownBase):
    def test_unseal_clears_all_sell_windows_even_monotonic(self):
        mod.PARAMS["sell_confirm_monotonic_enabled"] = True
        mod._STATE["sell_obs"] = {
            ("20261228", "002368.SZ", "stop_loss"): {"since": 1.0},
            ("20261228", "002368.SZ", "reduce"): {"since": 1.0},
            ("20261228", "002368.SZ", "take_profit"): {"since": 1.0},
            ("20261228", "002368.SZ", "custom_leg"): {"since": 1.0},
            ("20261228", "000001.SZ", "stop_loss"): {"since": 1.0},
            ("20261227", "002368.SZ", "stop_loss"): {"since": 1.0},
        }
        mod._STATE["buy_seen"] = {"002368.SZ": [1.0]}
        mod._STATE["sell_lines"] = {("20261228", "002368.SZ", "stop_loss"): 5.1}
        mod._STATE["sent"] = {("20261228", "002368.SZ", "SL002368")}
        mod._limit_down_seal_roll("20261228")
        src = {"last_price": 5.0, "bid1": 5.0, "ask1": 5.0,
               "bid_vol": 100.0, "ask_vol": 5000.0}
        self.assertFalse(mod._limit_down_note(
            "20261228", "002368.SZ", src, 5.0, "sealed", "floor_locked",
            100.0, None))
        src_open = dict(src, bid1=5.01, ask1=5.01, last_price=5.01)
        unsealed = mod._limit_down_note(
            "20261228", "002368.SZ", src_open, 5.0, "open", "bid_above_floor",
            110.0, None)
        self.assertTrue(unsealed)
        left = set(mod._STATE["sell_obs"])
        self.assertEqual(left, {("20261228", "000001.SZ", "stop_loss"),
                                ("20261227", "002368.SZ", "stop_loss")})
        self.assertEqual(mod._STATE["buy_seen"], {"002368.SZ": [1.0]})
        self.assertIn(("20261228", "002368.SZ", "stop_loss"),
                      mod._STATE["sell_lines"])
        self.assertEqual(mod._STATE["sent"],
                         {("20261228", "002368.SZ", "SL002368")})
        self.assertIn("LIMIT_DOWN_UNSEALED", self.logs[-1])
        self.assertIn("cleared=4", self.logs[-1])
        self.assertEqual(
            mod._STATE["sell_obs_counters"]["limit_down_unsealed_total"], 1)
        # unknown does not clear or change state
        mod._STATE["sell_obs"] = {("20261228", "002368.SZ", "stop_loss"):
                                  {"since": 1.0}}
        mod._limit_down_note("20261228", "002368.SZ", src, None, "sealed",
                             "floor_locked", 120.0, None)
        self.assertFalse(mod._limit_down_note(
            "20261228", "002368.SZ", src, None, "unknown", "no_down",
            130.0, None))
        self.assertTrue(mod._STATE["sell_obs"])
        self.assertTrue(mod._STATE["limit_down_seal"][
            ("20261228", "002368")]["sealed"])

    def test_clear_returns_removed_count(self):
        mod._STATE["sell_obs"] = {
            ("20261228", "002368.SZ", "stop_loss"): {"since": 1.0},
            ("20261228", "002368", "reduce"): {"since": 1.0},
            ("20261228", "002368.SZ", "take_profit"): {"since": 1.0},
        }
        n = mod._limit_down_clear_sell_windows("20261228", "002368.SZ")
        self.assertEqual(n, 3)
        self.assertEqual(mod._STATE["sell_obs"], {})


# 锁定封板/开板状态迁移跟踪与日志：同一天重复封死不刷屏，开板转换只记一次。
class TrackAndLogTest(LimitDownBase):
    def test_track_seal_and_unseal_transition(self):
        ctx = {"position_qty": 100.0, "last_price": 5.0, "bid1": 5.0,
               "ask1": 5.0, "bid_vol": 100.0, "ask_vol": 5000.0,
               "amount": 1000000.0, "time": 1700000000.0, "down_stop": 5.0}
        mod._limit_down_track("002368.SZ", ctx, "20261228", 100.0)
        self.assertTrue(mod._STATE["limit_down_seal"][
            ("20261228", "002368")]["sealed"])
        self.assertTrue(any("LIMIT_DOWN_SEALED" in x for x in self.logs))
        self.logs[:] = []
        mod._STATE["sell_obs"] = {("20261228", "002368", "stop_loss"):
                                  {"since": 1.0}}
        ctx_open = dict(ctx, last_price=5.01, bid1=5.01, ask1=5.01)
        mod._limit_down_track("002368.SZ", ctx_open, "20261228", 110.0)
        self.assertEqual(mod._STATE["sell_obs"], {})
        self.assertTrue(any("LIMIT_DOWN_UNSEALED" in x for x in self.logs))
        # non-held is not tracked
        self.logs[:] = []
        mod._limit_down_track("000001.SZ", dict(ctx, position_qty=0.0),
                              "20261228", 120.0)
        self.assertEqual(self.logs, [])

    def test_track_unknown_no_state_and_day_roll(self):
        ctx = {"position_qty": 100.0, "last_price": 5.0, "bid1": 5.0,
               "ask1": 5.0, "bid_vol": None, "ask_vol": 5000.0,
               "down_stop": 5.0}
        mod._limit_down_track("002368.SZ", ctx, "20261228", 100.0)
        self.assertEqual(mod._STATE["limit_down_seal"], {})
        self.assertTrue(any("limit_down track fail-open" in x for x in self.logs))
        # seal on day1 then new day starts clean (no unsealed event for old rec)
        good = dict(ctx, bid_vol=100.0)
        mod._limit_down_track("002368.SZ", good, "20261228", 100.0)
        self.assertTrue(mod._STATE["limit_down_seal"])
        self.logs[:] = []
        mod._limit_down_track("002368.SZ", dict(good, last_price=5.01,
                                               bid1=5.01, ask1=5.01),
                              "20261229", 200.0)
        self.assertEqual(mod._STATE["limit_down_seal"], {})
        self.assertEqual(mod._STATE["limit_down_seal_day"], "20261229")
        self.assertFalse(any("UNSEALED" in x for x in self.logs))

    def test_hourly_log_line(self):
        mod._STATE["limit_down_shadow"] = {"day": "20261228", "eval": 7,
                                           "sealed": 5, "strong": 2,
                                           "unsealed": 1}
        mod._STATE["sell_obs_counters"] = {"limit_down_unsealed_total": 3}
        mod._STATE["cov_log_key"] = None
        moment = datetime.datetime(2026, 12, 28, 10, 0)
        mod._run_round_log_hourly(["002368.SZ"], "20261228", moment,
                                  100000.0, 50000.0)
        joined = "\n".join(self.logs)
        self.assertIn(
            "limit_down_shadow eval=7 sealed=5 strong=2 unsealed=3", joined)


class PlaceGuardTest(LimitDownBase):
    def setUp(self):
        super().setUp()
        # WQ1：买单短码前缀与许可 kind 一致，且在已启用 builtin 清单内。
        mod.PARAMS["signal_codes"]["pullback_buy"] = "PB"
        mod.PARAMS["builtin_rules"] = ["pullback_buy"]
        self.saved_fn = mod._fn
        self.saved_session = mod._trade_session_ok
        self.po_calls = []

        def fake_po(*args):
            self.po_calls.append(args)

        mod._fn = lambda key: (fake_po if key == "passorder" else None)
        mod._trade_session_ok = lambda moment=None: (True, "ok")
        mod._STATE["acct"] = "ACC"
        mod._STATE["acct_ok"] = True
        mod._STATE["live"]["day"] = "20261228"

    def tearDown(self):
        mod._fn = self.saved_fn
        mod._trade_session_ok = self.saved_session
        super().tearDown()

    def _sig(self, side="sell"):
        return {"symbol": "002368.SZ", "side": side, "price": 5.0,
                "qty": 100, "short_code": "SL002368"}

    def _authorized(self, sig):
        # §QMT-PASSORDER-ADMISSION：经受信内部 caller sentinel 签发一次性 permit，
        # 不伪造字段绕过；不改变原测试对价格/成交/守卫顺序的断言。
        if sig["side"] == "sell":
            kind = "stop_loss"
        else:
            kind = "pullback_buy"
            sig["short_code"] = "PB002368"
        mod._issue_permit("builtin", mod._PERMIT_CALLER["builtin"],
                          "20261228", "ACC", sig, kind=kind)
        return sig

    def test_sealed_sell_blocked_before_remark_and_sent(self):
        ctx = FakeCtx({"002368.SZ": _raw_tick()}, _detail())
        ok, why = mod._place(ctx, self._authorized(self._sig("sell")))
        self.assertFalse(ok)
        self.assertEqual(why, "limit_down_sealed")
        self.assertEqual(self.po_calls, [])
        self.assertEqual(mod._STATE["sent"], set())
        self.assertEqual(mod._STATE["tp_place"], {})
        self.assertEqual(mod._STATE["tp_place_clear"], {})
        self.assertEqual(mod._STATE["ops"], [])
        self.assertEqual(mod._STATE["short_side"], {})

    def test_unsealed_reset_same_round_rejects(self):
        # earlier round saw sealed; order-time tick just opened
        sealed = {"position_qty": 100.0, "last_price": 5.0, "bid1": 5.0,
                  "ask1": 5.0, "bid_vol": 100.0, "ask_vol": 5000.0,
                  "down_stop": 5.0}
        mod._limit_down_track("002368.SZ", sealed, "20261228", 100.0)
        mod._STATE["sell_obs"] = {("20261228", "002368.SZ", "stop_loss"):
                                  {"since": 1.0}}
        ctx = FakeCtx({"002368.SZ": _raw_tick(last=5.01, bid=5.01, ask=5.01,
                                              bvol=0.0, avol=5000.0)},
                      _detail())
        ok, why = mod._place(ctx, self._authorized(self._sig("sell")))
        self.assertFalse(ok)
        self.assertEqual(why, "limit_down_unsealed_reset")
        self.assertEqual(self.po_calls, [])
        self.assertEqual(mod._STATE["sent"], set())
        self.assertEqual(mod._STATE["sell_obs"], {})

    def test_buy_side_and_switch_off_pass(self):
        ctx = FakeCtx({"002368.SZ": _raw_tick()}, _detail())
        ok, why = mod._place(ctx, self._authorized(self._sig("buy")))
        self.assertTrue(ok, why)
        self.assertEqual(len(self.po_calls), 1)
        mod.PARAMS["live_rules"] = {"qmt": {"risk_gate": {
            "limit_down_block_sell": False}}}
        ok, why = mod._place(ctx, self._authorized(self._sig("sell")))
        self.assertTrue(ok, why)
        self.assertEqual(len(self.po_calls), 2)

    def test_session_gate_priority_and_fail_open(self):
        ctx = FakeCtx({"002368.SZ": _raw_tick()}, _detail())
        mod._trade_session_ok = lambda moment=None: (
            False, "outside_trading_session")
        ok, why = mod._place(ctx, self._authorized(self._sig("sell")))
        self.assertEqual((ok, why), (False, "outside_trading_session"))
        self.assertEqual(self.po_calls, [])
        # unknown board / missing tick fails open (warn once)
        mod._trade_session_ok = lambda moment=None: (True, "ok")
        ctx2 = FakeCtx({}, None)
        ok, why = mod._place(ctx2, self._authorized(self._sig("sell")))
        self.assertTrue(ok, why)
        self.assertTrue(any("limit_down guard fail-open" in x
                            for x in self.logs))

    def test_sell_order_reports_guard_reason_and_t_action(self):
        ctx = FakeCtx({"002368.SZ": _raw_tick()}, _detail())
        saved_place = mod._place
        mod._place = lambda c, s: (False, "limit_down_sealed")
        try:
            summary = {"placed": [], "skipped": []}
            cctx = {"day": "20261228", "can_use_qty": 100}
            mod._run_round_sell_order(
                ctx, "002368.SZ", cctx,
                {"symbol": "002368.SZ", "side": "sell", "kind": "stop_loss",
                 "short_code": "SL002368", "price": 5.0, "qty": 100,
                 "amount": 500.0}, "20261228", summary, 5.1)
            self.assertEqual(summary["skipped"][-1]["reason"],
                             "limit_down_sealed")
            # T action sell also maps the refusal to t_skips
            mod._tick_of = (lambda c, s: {"last_price": 5.0})
            t_actions = {"open": 0, "balance": 0, "close": 0,
                         "cancel": 0, "hold": 0}
            t_skips = {}
            act = {"action": "close_out", "side": "sell", "qty": 100,
                   "short_code": "T002368", "detail": {"close_order": True}}
            saved_tick = getattr(mod, "_tick_of")
            mod._apply_t_action(ctx, act, None, "002368.SZ", "20261228",
                                summary, t_actions, t_skips)
            self.assertEqual(t_skips.get("limit_down_sealed"), 1)
            self.assertEqual(t_actions["close"], 0)
        finally:
            mod._place = saved_place


# 静态源码锁：钉死 _limit_down_guard 调用顺序、live_rules 开关来源与无网络/文件 IO。
class SourceLockTest(unittest.TestCase):
    def test_source_locks(self):
        with open(os.path.join(GATEWAY, "qmt_internal_strategy.py"),
                  encoding="utf-8") as fh:
            src = fh.read()
        for name in ("_limit_down_sealed_of", "_limit_down_block_sell_enabled",
                     "_limit_down_track", "_limit_down_guard",
                     "_limit_down_note", "_limit_down_clear_sell_windows",
                     "_limit_down_seal_shadow_of"):
            self.assertIn("def %s(" % name, src)
        sealed_fn = src[src.index("def _limit_down_sealed_of("):]
        sealed_fn = sealed_fn[:sealed_fn.index("\ndef ")]
        for bad in ("_limit_down_seal_shadow_of", "_LIMIT_DOWN_SHADOW_",
                    "strong"):
            self.assertNotIn(bad, sealed_fn)
        guard_fn = src[src.index("def _limit_down_guard("):]
        guard_fn = guard_fn[:guard_fn.index("\ndef ")]
        self.assertIn("_fresh_tick_of(ContextInfo, raw_symbol)", guard_fn)
        self.assertIn("_resolve_board_limits(", guard_fn)
        self.assertIn("_pc.get(raw_symbol) or _pc.get(symbol)", guard_fn)
        self.assertIn('return False, "limit_down_sealed"', guard_fn)
        self.assertIn('return False, "limit_down_unsealed_reset"', guard_fn)
        self.assertIn(
            '"limit_down guard fail-open sym=%s reason=%s" % (symbol, reason)',
            guard_fn)
        place_fn = src[src.index("def _place(ContextInfo, signal):"):]
        place_fn = place_fn[:place_fn.index("\ndef ")]
        i_session = place_fn.index("_trade_session_ok()")
        i_guard = place_fn.index("_limit_down_guard(ContextInfo, signal)")
        i_remark = place_fn.index("build_remark(")
        self.assertLess(i_session, i_guard)
        self.assertLess(i_guard, i_remark)
        clear_fn = src[src.index("def _limit_down_clear_sell_windows("):]
        clear_fn = clear_fn[:clear_fn.index("\ndef ")]
        self.assertIn("_sell_obs_clear(day, symbol, kind, None)", clear_fn)
        note_fn = src[src.index("def _limit_down_note("):]
        note_fn = note_fn[:note_fn.index("\ndef ")]
        for tok in ("LIMIT_DOWN_SEALED", "LIMIT_DOWN_UNSEALED",
                    "_limit_down_clear_sell_windows(", "return True"):
            self.assertIn(tok, note_fn)
        # switch only reads live_rules
        sw_fn = src[src.index("def _limit_down_block_sell_enabled("):]
        sw_fn = sw_fn[:sw_fn.index("\ndef ")]
        for tok in ("live_rules", "limit_down_block_sell", "is False"):
            self.assertIn(tok, sw_fn)
        self.assertNotIn('PARAMS.get("limit_down_block_sell")', src)
        self.assertNotIn('PARAMS["limit_down_block_sell"]', src)
        # prepare tracker placement
        prep_fn = src[src.index("def _run_round_ctx_prep("):]
        prep_fn = prep_fn[:prep_fn.index("\ndef ")]
        self.assertLess(prep_fn.index("_limit_down_track(symbol, ctx, day,"),
                        prep_fn.index("return ctx, bull, now_ts"))
        self.assertLess(src.index("_run_round_ctx_prep("),
                        src.index("_run_round_sell_ladder("))
        # hourly shadow line
        log_fn = src[src.index("def _run_round_log_hourly("):]
        log_fn = log_fn[:log_fn.index("\ndef ")]
        self.assertIn("limit_down_shadow eval=", log_fn)
        # confirm_sell anchors untouched
        self.assertIn(
            "def _confirm_sell(day, symbol, kind, now, last, rebound=True):",
            src)
        self.assertEqual(src.count("_confirm_sell("), 6)
        self.assertEqual(
            src.count("_confirm_sell(day, symbol, kind, now_ts, last, "
                      "rebound=False)"), 1)
        # no cooldown keys
        self.assertNotIn("limit_down_cooldown", src)
        self.assertNotIn("unsealed_cooldown", src)
        # normalize_tick source locks
        with open(os.path.join(GATEWAY, "local_executor.py"),
                  encoding="utf-8") as fh:
            lex_src = fh.read()
        nt = lex_src[lex_src.index("def normalize_tick("):]
        nt = nt[:nt.index("\n# The rule layer")]
        for tok in ("bidVol", "askVol", '"time"', '"tickTime"',
                    '"bid_vol"', '"ask_vol"'):
            self.assertIn(tok, nt)
        # pure ASCII on both carrier files
        for path in ("qmt_internal_strategy.py", "local_executor.py"):
            with open(os.path.join(GATEWAY, path), "rb") as fh:
                data = fh.read()
            self.assertTrue(all(b < 128 for b in data), path)


if __name__ == "__main__":
    unittest.main()
