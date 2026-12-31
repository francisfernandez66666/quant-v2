# -*- coding: utf-8 -*-
"""2026-11-10 replay regression (PLAN_CARRIER_RISK_REBUILD P3).

Replays the shape of the 11-10 09:30 incident against the rebuilt run_round.
Acceptance points are the GATE verdicts (blocked / allowed / amount), not
tick-level precision: the scenario fixtures stand in for the day's real
sequence, which the sandbox has no archived ticks for (PLAN section 6 item 6).
"""
import importlib.util
import os
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
sys.path.insert(0, os.path.join(REPO, "qmt_gateway"))

BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")

_T1 = datetime(2026, 11, 10, 9, 33, 0)
# 2026-11-26 P2: the confirm window now needs a real TIME span, not just two
# rounds. 09:36:00 is exactly buy_confirm_min_span_sec (180 s) after _T1.
_T2 = datetime(2026, 11, 10, 9, 36, 0)


def build_sandbox(out_dir):
    proc = subprocess.run([sys.executable, BUILDER, "--target", "sandbox", "--out-dir", out_dir],
                          capture_output=True, text=True, cwd=REPO)
    path = ""
    for token in proc.stdout.replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    return proc.returncode, proc.stdout + proc.stderr, path


class _Row(object):
    def __init__(self, **fields):
        for k, v in fields.items():
            setattr(self, k, v)


class _Counter(object):
    """Counter tables: ACCOUNT / POSITION / ORDER / DEAL, configurable per scenario."""

    def __init__(self, positions=(), deals=(), orders=(),
                 cash=500000.0, total=500000.0):
        self.positions = list(positions)
        self.deals = list(deals)
        self.orders = list(orders)
        self.cash = cash
        self.total = total

    def __call__(self, acct, kind, table):
        if table == "POSITION":
            return list(self.positions)
        if table == "ACCOUNT":
            return [_Row(m_dAvailable=self.cash, m_dBalance=self.total)]
        if table == "DEAL":
            return list(self.deals)
        return list(self.orders)


def _Pos(symbol, qty=1000, cost=10.0, can_use=0, mv=10000.0):
    return _Row(m_strInstrumentID=symbol, stock_code=symbol, m_nVolume=qty,
                volume=qty, m_dOpenPrice=cost, open_price=cost,
                m_nCanUseVolume=can_use, can_use_volume=can_use,
                m_dMarketValue=mv, market_value=mv)


class _Clock(object):
    """Controllable clock: run_round's confirm window and ops budget read
    time.time() through the module's own `time` binding, so tests swap it."""

    def __init__(self):
        self.now = 0.0

    def time(self):
        return self.now


class _Ctx(object):
    def __init__(self, ticks):
        self._ticks = ticks

    def get_full_tick(self, symbols):
        return dict((s, self._ticks.get(s, {})) for s in symbols)

    def get_market_data_ex(self, *args, **kwargs):
        return {}

    def get_instrument_detail(self, symbol):
        # 2026-12-01 owner 板价闸：买入定价腿会先读 UpStopPrice/DownStopPrice，
        # 假上下文缺这两个读数时整条买入链会落进 limit_price_unavailable（fail-closed），
        # 回放用例就会以"0 笔成交"红掉。给 ±10% 的带子，不改任何断言值。
        px = (self._ticks.get(symbol) or {}).get("lastPrice") or 10.0
        return {"UpStopPrice": round(px * 1.1, 2), "DownStopPrice": round(px * 0.9, 2)}


def _tick(price=10.0, volume=200000, amount=2000000.0):
    """Raw QMT-shaped tick (normalize_tick reads lastPrice/lastClose/askPrice...)."""
    t = {"lastPrice": price, "lastClose": 10.0, "open": 10.0, "high": price,
         "low": 9.9, "askPrice": [price + 0.01], "bidPrice": [price]}
    if volume is not None:
        t["volume"] = volume
    if amount is not None:
        t["amount"] = amount
    return t


SYM = "600000.SH"


def _buy_signal(price=9.7, qty=1100, short="PB600000"):
    return {"side": "buy", "short_code": short, "qty": qty, "price": price,
            "amount": round(price * qty, 2), "symbol": SYM}


class ReplayTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = build_sandbox(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        spec = importlib.util.spec_from_file_location("replay_mod", path)
        cls.mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.mod)
        # Rule functions are patched per test; remember the originals so each
        # _reset starts from the artifact's own rule layer, never the previous
        # test's stubs.
        cls._orig_rules = {name: getattr(cls.mod, name)
                           for name in ("rule_pullback_buy", "rule_take_profit",
                                        "rule_stop_loss")}
        cls._orig_cap = cls.mod.PARAMS.get("order_amount_cap")
        # 2026-12-31 owner 全开三枚执行腿后，本文件的 11-10 历史回放场景按既有
        # 「摘掉分钟窗键走 legacy」口径显式钉住三腿，保留原有闸门/价格断言。
        cls._orig_exec_cfgs = {k: dict(cls.mod.PARAMS.get(k) or {})
                               for k in ("idle_exit_cfg", "vwap_fill_cfg", "signal_heat_cfg")}

    # 每个用例前把柜台桩、行情与账户映射复位到同一基线，避免用例间相互污染。
    def _reset(self, counter, symbol="600000.SH", tick=None, maps=True):
        mod = self.mod
        mod._SANDBOX_FNS.update({
            "passorder": lambda *a: self.placed.append(a),
            "cancel": lambda *a: None,
            "get_account": lambda *a: "8001",
            "get_trade_detail_data": counter})
        mod._STATE.update({"acct": "8001", "acct_type": "", "ops": [],
                           "cancel_tried": [], "warned": {}, "last_round": 0.0,
                           "sent": set(), "buy_intents": set(),
                           "buy_amounts": {}, "buy_seen": {},
                           # §SELL-BASIS-FREEZE / §SELL-OBS-WINDOW 2026-11-23:
                           # day-keyed state must not leak between scenarios.
                           "basis": {}, "basis_day": "",
                           "sell_obs": {}, "sell_obs_day": "",
                           # §BUY-RETRY-GATE 2026-11-23: the per-(day, symbol)
                           # attempt journal is day-keyed state too -- a scenario
                           # that already sent one buy must not leak its attempt
                           # into the next one (same day, same symbol).
                           "buy_tries": {}, "buy_tries_day": ""})
        # §TP-LADDER 2026-11-24: `tp_fired` 是**当日**的止盈留痕（回买闸的证据腿）。
        # s5c 在 600000 上发过一笔 TP 卖出，随后的 s6/s7 是**同一天同一只票**——
        # 按 owner 裁决 7 本来就该被 `tp_rebuy_block` 挡下。用例要测的是别的闸，
        # 所以这里像 basis/sell_obs/buy_tries 一样把它复位（这是夹具清理，不是放松断言，
        # 那两条"当天止盈过不许回买"的行为由 test_tp_ladder_20261124.py 正面锁）。
        mod._STATE.update({"tp_fired": set(), "tp_stage_mem": {}})
        # §PROTECTIVE-WATERLINE 2026-12-29：冻结成本/日志节流/独立持仓保护通道
        # 计时器都是按日进程态；各场景复用同一天同一只票但成本不同，必须清零，
        # 否则 s5a 的冻结成本会漏进 s5b（英文原注：frozen episode basis etc.）。
        mod._STATE.update({"protective_basis": {}, "protective_cost_logged": set(),
                           "last_protect_round": 0.0, "round_in_flight": False,
                           "full_scan_job": None, "round_tick_ns": "full",
                           "held_protect_log_key": None,
                           "tick_snapshot": {}, "tick_snapshot_round": None,
                           "tick_snapshot_held": {}, "tick_snapshot_held_round": None,
                           "round_moment": None,
                           "sell_obs_restore_day": "", "sell_obs_snap_body": "",
                           "sell_obs_snap_at": 0.0, "sell_obs_snap_emitted": False})
        self.placed = []
        for name, fn in self._orig_rules.items():
            setattr(self.mod, name, fn)
        self.mod.PARAMS["order_amount_cap"] = self._orig_cap
        mod.PARAMS.setdefault("symbols", [symbol])
        mod.PARAMS["symbols"] = [symbol]
        if maps:
            mod.PARAMS["industry_map"] = {symbol: "BANK"}
            mod.PARAMS["concept_map"] = {symbol: "CSI"}
        mod.PARAMS["emergency_stop"] = False
        # 2026-12-29: bull is shift-only; deterministic buy goes via ported leg.
        mod.PARAMS["rule_arm"] = {"fac_replay_probe": "live"}
        mod.PARAMS["enabled_strategies"] = list(
            mod.PARAMS.get("enabled_strategies") or []) + ["fac_replay_probe"]
        mod.PARAMS["_PORTED_RULES_FORCED_OFF"] = True
        # CLOUD-BOX-UNIFY ITEM-1：本文件的场景按 3 分钟两跳推进（s5c 的
        # CAN_USE 裁剪用例就是 09:33 → 09:36），而生产默认的观察窗已换成分钟
        # （通用 15 / 止损 5 / 移动止盈 15）。这里显式摘掉四个分钟窗键，让这些
        # 场景继续走 legacy「轮数+秒数」路径——它们要测的是裁剪与闸门，不是窗长。
        for _minute_key in ("sell_confirm_window_min",
                            "sell_confirm_window_min_stop_loss",
                            "sell_confirm_window_min_take_profit",
                            "sell_confirm_window_min_take_profit_clear",
                            "sell_confirm_window_cap_min"):
            mod.PARAMS.pop(_minute_key, None)
        # 借用 _reset 的外部夹具（如 _Harness）未必跑过 ReplayTest.setUpClass，
        # 缺失类级快照时直接从当前 PARAMS 取一份基线再钉关。
        _orig_exec = getattr(self, "_orig_exec_cfgs", None)
        if _orig_exec is None:
            _orig_exec = {k: dict(mod.PARAMS.get(k) or {})
                          for k in ("idle_exit_cfg", "vwap_fill_cfg", "signal_heat_cfg")}
        for _cfg_key, _cfg_val in _orig_exec.items():
            mod.PARAMS[_cfg_key] = dict(_cfg_val, enabled=False)
        mod._STATE["signal_heat"] = {}
        mod._STATE["idle_exit"] = {}
        # One deterministic buy signal per round, injected via an admitted
        # ported rule (gate behaviour is the acceptance point, not the rule).
        self._signal = _buy_signal()
        mod._PORTED_RULES.clear()
        mod._PORTED_RULES["fac_replay_probe"] = (
            lambda params, ctx: dict(self._signal) if self._signal else None,
            "fac_replay_probe")
        self.counter = counter
        self.symbol = symbol
        self.tick = tick or _tick()
        self.clock = _Clock()
        mod.time = self.clock

    def _run_two_rounds(self):
        self.clock.now = _T1.timestamp()
        self.mod.run_round(_Ctx({self.symbol: self.tick}), _T1)
        self.clock.now = _T2.timestamp()
        return self.mod.run_round(_Ctx({self.symbol: self.tick}), _T2)

    # ---- scenario 1: a normal symbol buys AT MOST ONCE and within the 35% cap ----
    def test_s1_normal_symbol_single_buy_within_cap(self):
        self._reset(_Counter(
            positions=[_Pos(SYM, qty=0, cost=0.0, can_use=0, mv=0.0)]))
        summary = self._run_two_rounds()
        self.assertEqual(len(self.placed), 1, "a normal symbol must buy at most once")
        self.assertEqual(summary["placed"], [self._signal["short_code"]])
        amount = float(self.placed[0][5]) * int(self.placed[0][6])
        self.assertLessEqual(amount, 500000.0 * 0.35,
                             "single-stock value must stay within the 35%% cap")

    # ---- scenario 2: the regulated symbol (000520) buys NOTHING ----
    def test_s2_regulated_symbol_zero_orders(self):
        self._reset(_Counter(), symbol="000520.SZ")
        self.mod.PARAMS["risk_list_static"] = ["000520.SZ"]
        self._signal = _buy_signal(short="PB000520")
        summary = self._run_two_rounds()
        self.assertEqual(self.placed, [])
        reasons = [s["reason"] for s in summary["skipped"]]
        self.assertIn("static_risk_list", reasons)

    # ---- scenario 3: tick without amount/volume => VWAP missing => no buy ----
    def test_s3_missing_vwap_no_buy(self):
        self._reset(_Counter(), tick=_tick(volume=None, amount=None))
        summary = self._run_two_rounds()
        self.assertEqual(self.placed, [])
        reasons = [s["reason"] for s in summary["skipped"]]
        self.assertIn("vwap_missing", reasons)

    def test_s3b_suspect_vwap_no_buy(self):
        """amount/volume wildly off the last price => VWAP suspect => no buy."""
        self._reset(_Counter(), tick=_tick(price=10.0, volume=100, amount=100000000.0))
        summary = self._run_two_rounds()
        self.assertEqual(self.placed, [])
        self.assertTrue(any(s["reason"].startswith("vwap_")
                            for s in summary["skipped"]))

    # ---- scenario 4: a NEW position whose final lot-rounded amount < 10k => 0 orders ----
    def test_s4_new_position_below_min_amount_abandoned(self):
        self._reset(_Counter(), tick=_tick(price=33.0, amount=6600000.0))
        self.mod.PARAMS["order_amount_cap"] = 10000.0
        self._signal = _buy_signal(price=33.0, qty=300)  # 9900 < 10000: shred, abandon whole
        summary = self._run_two_rounds()
        self.assertEqual(self.placed, [], "a sub-10k NEW buy must be abandoned whole")
        self.assertTrue(any(s["reason"] == "min_order_amount" for s in summary["skipped"]))

    # ---- scenario 5a: an ADD below 10k is allowed (Q7 exemption), other gates live ----
    def test_s5a_add_below_min_amount_allowed(self):
        self._reset(_Counter(
            positions=[_Pos(SYM, qty=1000, cost=33.0, can_use=0, mv=33000.0)]),
            tick=_tick(price=33.0, amount=6600000.0))
        self.mod.PARAMS["order_amount_cap"] = 5000.0
        self._signal = _buy_signal(price=33.0, qty=100)  # 3300: small add, Q7 exemption
        summary = self._run_two_rounds()
        self.assertEqual(len(self.placed), 1, "an ADD may be small (Q7 exemption)")
        # ...but the single-stock cap still binds: 35% of 500k, held 10k.
        amount = float(self.placed[0][5]) * int(self.placed[0][6])
        self.assertLessEqual(amount, 500000.0 * 0.35 - 10000.0)

    # ---- scenario 5b: a T-leg small buy is allowed and skips the confirm window ----
    def test_s5b_t_leg_small_buy_allowed_first_round(self):
        self._reset(_Counter(
            positions=[_Pos(SYM, qty=1000, cost=10.0, can_use=0, mv=10000.0)]))
        self._signal = _buy_signal(price=9.7, qty=100, short="t0:T1")
        self.clock.now = _T1.timestamp()
        summary = self.mod.run_round(_Ctx({self.symbol: self.tick}), _T1)
        self.assertEqual(len(self.placed), 1, "a T-leg small buy runs on round one")
        self.assertEqual(summary["placed"], ["t0:T1"])

    # ---- scenario 5c: a small SELL is governed by can_use (T+1) ----
    def test_s5c_sell_clipped_to_can_use(self):
        self._reset(_Counter(
            positions=[_Pos(SYM, qty=1000, cost=10.0, can_use=200, mv=10000.0)]))
        self._signal = None

        def sell_signal(params, ctx):
            return {"side": "sell", "short_code": "TP600000", "qty": 1000,
                    "price": 10.5, "amount": 10500.0, "symbol": SYM}
        self.mod._PORTED_RULES.clear()
        self.mod.rule_take_profit = lambda params, ctx: sell_signal(params, ctx)
        # HUANGTAI-TP-AUDIT-20261207: take_profit is now subject to the sell
        # observation window, so the first hit is pending by design; the second
        # round (3 minutes later) confirms. This scenario's point stays the same:
        # the CAN_USE clip, not the window timing.
        self.clock.now = _T1.timestamp()
        self.mod.run_round(_Ctx({self.symbol: self.tick}), _T1)
        self.clock.now = _T2.timestamp()
        summary = self.mod.run_round(_Ctx({self.symbol: self.tick}), _T2)
        self.assertEqual(len(self.placed), 1, "the sellable 200 shares are clipped and sent")
        self.assertEqual(int(self.placed[0][6]), 200, "qty must be clipped to can_use")

    def test_s5c2_sell_without_can_use_declines(self):
        self._reset(_Counter(
            positions=[_Pos(SYM, qty=1000, cost=10.0, can_use=None, mv=10000.0)]))
        self._signal = None

        def sell_signal(params, ctx):
            return {"side": "sell", "short_code": "TP600000", "qty": 1000,
                    "price": 10.5, "amount": 10500.0, "symbol": SYM}
        self.mod._PORTED_RULES.clear()
        self.mod.rule_take_profit = lambda params, ctx: sell_signal(params, ctx)
        self.mod.run_round(_Ctx({self.symbol: self.tick}), _T1)
        self.assertEqual(self.placed, [], "an unreadable can_use must refuse the exit")

    # ---- guard: emergency_stop refuses every buy, sells still run ----
    def test_s6_emergency_stop_blocks_buys_only(self):
        self._reset(_Counter())
        self.mod.PARAMS["emergency_stop"] = True
        summary = self._run_two_rounds()
        self.assertEqual(self.placed, [])
        self.assertTrue(any(s["reason"] == "emergency_stop" for s in summary["skipped"]))

    # ---- guard: minute-scale matched fills (1212/1818...) are NOT violations ----
    def test_s7_matched_fills_do_not_block_buys(self):
        """Small per-lot matched rows in DEAL are counter fill shapes, not
        rogue orders: a day of them with zero realized loss must not trip
        the day-loss fuse nor block a fresh buy."""
        deals = [_Row(m_strInstrumentID=SYM, stock_code=SYM,
                      m_dPrice=9.7, traded_price=9.7, m_nVolume=1212,
                      traded_volume=1212, m_dTradeAmount=11756.4, amount=11756.4,
                      m_nOrderType=23, order_type=23)
                 for _ in range(6)]
        self._reset(_Counter(deals=deals))
        summary = self._run_two_rounds()
        self.assertEqual(len(self.placed), 1, "matched fills are not violations")


if __name__ == "__main__":
    unittest.main()
