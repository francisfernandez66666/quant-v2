# test_sell_hit_refresh_20261228.py -- protective leg hit-mode price refresh.
#
# Covers:
#   1. stop_loss / reduce hit mode prices from fresh bid1 via
#      _tp_order_price(mode="hit") = min(line, bid1 - ticks*0.01), never last;
#   2. fresh unreadable / missing or invalid bid1 fails closed
#      (sell_price_refresh_unavailable), hit_ctx has last_price popped;
#   3. tp_sell_hit_enabled=false / sell_price_refresh_enabled=false roll back;
#   4. non-protective legs (TP/TT/factor/T) still use legacy last refresh;
#   5. board clamp still applies after refresh;
#   6. exec_price_policy_enabled=true stays on _exec_price_at_placement;
#   7. below-line readout works for SL/RD, remark_reason stays untouched;
#   8. _confirm_sell signature / 5 calls / rebound=False single call unchanged.
import copy
import importlib.util
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
sys.path.insert(0, GATEWAY)

import local_executor as lex  # noqa: E402

_SRC_PATH = os.path.join(GATEWAY, "qmt_internal_strategy.py")
_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_sell_hit_refresh_20261228", _SRC_PATH)
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)

# Raw template lacks the RULE LAYER names injected by the production artifact.
mod._protective_mode = lex._protective_mode
mod._tp_order_price = lex._tp_order_price
mod.normalize_tick = lex.normalize_tick


def _raw_tick(last, bid, ask, prev_close=None):
    raw = {"lastPrice": last,
           "lastClose": prev_close if prev_close is not None else last,
           "open": last, "high": last, "low": last,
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


def _params(**over):
    p = {
        "sell_price_refresh_enabled": True,
        "sell_price_stale_dev_pct": 0.5,
        "tp_sell_hit_enabled": True,
        "sell_hit_buffer_ticks": 1.0,
        "signal_codes": {"stop_loss": "SL", "reduce_position": "RD"},
        "lot_size": 100,
        "exec_price_policy_enabled": False,
    }
    p.update(over)
    return p


def _state():
    return {
        "sent": set(), "sell_lines": {}, "warned": {}, "sell_obs": {},
        "sell_obs_day": "", "sell_obs_restore_day": "",
        "sell_obs_snap_body": "", "sell_obs_snap_at": 0.0,
        "sell_obs_snap_emitted": False, "sell_obs_counters": {},
        "sell_obs_restore_fail_seen": set(), "tp_place": {},
        "tp_place_clear": {}, "sell_bull_at": {}, "buy_seen": {},
        "buy_seen_day": "", "buy_intent": {}, "docs": {},
        "exec_mid_seen": {}, "port_sell_defer": {}, "port_sell_tally": {},
    }


class ProtectiveLegHelperTest(unittest.TestCase):
    def setUp(self):
        self.saved_params = copy.deepcopy(mod.PARAMS)

    def tearDown(self):
        mod.PARAMS.clear()
        mod.PARAMS.update(self.saved_params)

    # 锁定保护腿判定优先取 signal.kind，reduce_position 回退 short 码且不误认普通卖腿。
    def test_protective_leg_kind_and_short_fallback(self):
        mod.PARAMS.clear()
        mod.PARAMS.update({"signal_codes": {"stop_loss": "SL",
                                            "reduce_position": "RD"}})
        self.assertEqual(mod._protective_leg_of_signal({"kind": "stop_loss"}),
                         "stop_loss")
        self.assertEqual(mod._protective_leg_of_signal({"kind": "reduce"}),
                         "reduce")
        self.assertEqual(mod._protective_leg_of_signal(
            {"kind": "reduce_position"}), "reduce")
        self.assertEqual(mod._protective_leg_of_signal(
            {"short_code": "SL600721"}), "stop_loss")
        self.assertEqual(mod._protective_leg_of_signal(
            {"short_code": "RD600721"}), "reduce")
        self.assertEqual(mod._protective_leg_of_signal(
            {"kind": "take_profit", "short_code": "TP600721"}), "")
        self.assertEqual(mod._protective_leg_of_signal(None), "")

    def test_tp_leg_of_short_not_extended_to_sl_rd(self):
        mod.PARAMS.clear()
        mod.PARAMS.update({"signal_codes": {
            "take_profit": "TP", "reduce_position": "RD",
            "stop_loss": "SL"}})
        self.assertEqual(mod._tp_leg_of_short("TP600721"), "take_profit")
        self.assertEqual(mod._tp_leg_of_short("SL600721"), "")
        self.assertEqual(mod._tp_leg_of_short("RD600721"), "")


# 构造 sell_hit_refresh 沙箱：恢复 PARAMS 与内部函数，避免用例间状态泄漏。
class SellHitRefreshTest(unittest.TestCase):
    def setUp(self):
        self.saved_params = copy.deepcopy(mod.PARAMS)
        self.saved_state = copy.deepcopy(mod._STATE)
        self.saved_place = mod._place
        self.saved_log = mod._log
        mod.PARAMS.clear()
        mod.PARAMS.update(_params())
        mod._STATE.clear()
        mod._STATE.update(_state())
        self.logs = []
        mod._log = lambda msg: self.logs.append(str(msg))
        self.placed = []
        mod._place = lambda ctx, sig: (self.placed.append(dict(sig)) or True,
                                       "ok")

    def tearDown(self):
        mod.PARAMS.clear()
        mod.PARAMS.update(self.saved_params)
        mod._STATE.clear()
        mod._STATE.update(self.saved_state)
        mod._place = self.saved_place
        mod._log = self.saved_log

    def _ctx(self, last=8.46, bid=8.45, ask=8.47, detail=None, fail=False):
        ticks = {}
        if bid is not None:
            ticks["600721.SH"] = _raw_tick(last, bid, ask, prev_close=8.6)
        if detail is None:
            detail = {"UpStopPrice": 11.00, "DownStopPrice": 7.00}
        return FakeContext(ticks=ticks, detail=detail, fail=fail)

    def _sig(self, kind="stop_loss", short="SL600721", price=8.54,
             qty=100):
        return {"symbol": "600721.SH", "side": "sell", "kind": kind,
                "short_code": short, "price": price,
                "amount": round(qty * price, 2), "qty": qty}

    def _cctx(self, **over):
        c = {"day": "20261228", "prev_close": 8.6, "can_use_qty": 100,
             "last_price": 8.46, "position_qty": 100}
        c.update(over)
        return c

    def test_600721_hit_price_uses_fresh_bid_not_last(self):
        cctx = self._ctx()
        sig = self._sig()
        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(cctx, "600721.SH", self._cctx(), sig,
                                  "20261228", summary, 8.6656)
        self.assertEqual(len(self.placed), 1, summary)
        px = self.placed[0]["price"]
        self.assertAlmostEqual(px, 8.44, places=2)
        self.assertNotEqual(px, 8.46)
        self.assertEqual(self.placed[0]["amount"], round(100 * 8.44, 2))
        self.assertTrue(any("sell_hit_refresh" in x for x in self.logs))

    def test_hit_ctx_pops_last_price_and_uses_line(self):
        seen_ctx = []

        def spy(params, ctx, line, basis, mode=None):
            seen_ctx.append((dict(ctx), line, basis, mode))
            return min(float(line), float(ctx["bid1"]) - 0.01)

        # 以 spy 替换 _tp_order_price，验证命中刷新路径的报价来源与失败早退。
        saved_tp = mod._tp_order_price
        mod._tp_order_price = spy
        try:
            out, ok, why = mod._apply_sell_hit_refresh(
                self._ctx(), "600721.SH", self._sig(), self._cctx(), "20261228",
                8.6656)
        finally:
            mod._tp_order_price = saved_tp
        self.assertTrue(ok, why)
        self.assertEqual(why, "sell_hit_refreshed")
        self.assertEqual(out["price"], 8.44)
        self.assertEqual(len(seen_ctx), 1)
        hit_ctx, line, basis, mode = seen_ctx[0]
        self.assertNotIn("last_price", hit_ctx)
        self.assertEqual(hit_ctx["bid1"], 8.45)
        self.assertEqual(line, 8.6656)
        self.assertIsNone(basis)
        self.assertEqual(mode, "hit")

    def test_line_fallback_sell_lines_state(self):
        mod._STATE["sell_lines"][("20261228", "600721.SH", "stop_loss")] = 8.60
        out, ok, why = mod._apply_sell_hit_refresh(
            self._ctx(bid=8.55, ask=8.57), "600721.SH", self._sig(),
            self._cctx(), "20261228", None)
        self.assertTrue(ok, why)
        # min(line 8.60, bid 8.55 - 0.01) = 8.54
        self.assertEqual(out["price"], 8.54)

    # 锁定新鲜盘口不可得或买一价异常时 fail-closed，绝不按陈旧快照价发保护单。
    def test_fresh_unavailable_or_bad_bid_fails_closed(self):
        cases = [
            FakeContext(fail=True),
            FakeContext(ticks={}),
            self._ctx(bid=0.0),
            self._ctx(bid=-1.0),
            self._ctx(bid=float("nan")),
            self._ctx(bid=float("inf")),
        ]
        for cctx in cases:
            out, ok, why = mod._apply_sell_hit_refresh(
                cctx, "600721.SH", self._sig(), self._cctx(), "20261228",
                8.6656)
            self.assertFalse(ok)
            self.assertEqual(why, "sell_price_refresh_unavailable")
            self.assertEqual(out["price"], 8.54)

        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(FakeContext(fail=True), "600721.SH",
                                  self._cctx(), self._sig(), "20261228",
                                  summary, 8.6656)
        self.assertEqual(self.placed, [])
        self.assertEqual(summary["skipped"][0]["reason"],
                         "sell_price_refresh_unavailable")

    def test_hit_rollback_when_tp_sell_hit_disabled(self):
        mod.PARAMS["tp_sell_hit_enabled"] = False
        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(self._ctx(), "600721.SH", self._cctx(),
                                  self._sig(), "20261228", summary, 8.6656)
        self.assertEqual(len(self.placed), 1, summary)
        # Old path uses fresh last_price (deviation 8.54 -> 8.46 triggers).
        self.assertEqual(self.placed[0]["price"], 8.46)

    # 开关关闭时保留快照价原路径，逐字节不触发命中刷新。
    def test_refresh_off_keeps_snapshot_price(self):
        mod.PARAMS["sell_price_refresh_enabled"] = False
        calls = []
        old = mod._fresh_tick_of
        mod._fresh_tick_of = lambda c, s: (calls.append(s) or {})
        try:
            out, ok, why = mod._apply_sell_hit_refresh(
                self._ctx(), "600721.SH", self._sig(), self._cctx(), "20261228",
                8.6656)
            self.assertIs(out, out)
            self.assertTrue(ok)
            self.assertEqual(why, "")
            self.assertEqual(out["price"], 8.54)
            self.assertEqual(calls, [])
        finally:
            mod._fresh_tick_of = old

    def test_non_protective_leg_still_uses_last_refresh(self):
        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(self._ctx(), "600721.SH", self._cctx(),
                                  self._sig(kind="take_profit",
                                            short="TP600721"),
                                  "20261228", summary, 8.6656)
        self.assertEqual(len(self.placed), 1, summary)
        self.assertEqual(self.placed[0]["price"], 8.46)

    def test_board_clamp_still_applies(self):
        cctx = self._ctx(detail={"UpStopPrice": 9.00, "DownStopPrice": 8.50})
        summary = {"placed": [], "skipped": []}
        mod._run_round_sell_order(cctx, "600721.SH", self._cctx(),
                                  self._sig(), "20261228", summary, 8.6656)
        self.assertEqual(len(self.placed), 1, summary)
        self.assertEqual(self.placed[0]["price"], 8.50)
        self.assertEqual(self.placed[0]["limit_source"], "instrument")

    # 执行价策略开启时不重复刷新：两条策略互斥，防止价格被二次改写。
    def test_exec_policy_path_untouched(self):
        mod.PARAMS["exec_price_policy_enabled"] = True
        calls = []
        saved_exec = mod._exec_price_at_placement
        saved_quote = mod._fresh_quote_of
        saved_hit = mod._apply_sell_hit_refresh
        mod._fresh_quote_of = lambda c, s: (calls.append(("quote", s)) or
                                            {"bid1": 8.45, "ask1": 8.47,
                                             "last_price": 8.46})
        mod._exec_price_at_placement = (
            lambda params, sym, side, leg, sig, ctx, fresh:
            (calls.append(("exec", sym, leg)) or
             (dict(sig, price=8.43, signal_price=sig.get("price")), True, "ok")))
        mod._apply_sell_hit_refresh = (
            lambda *a: (_ for _ in ()).throw(AssertionError("hit refresh called")))
        try:
            summary = {"placed": [], "skipped": []}
            mod._run_round_sell_order(self._ctx(), "600721.SH", self._cctx(),
                                      self._sig(), "20261228", summary, 8.6656)
        finally:
            mod._exec_price_at_placement = saved_exec
            mod._fresh_quote_of = saved_quote
            mod._apply_sell_hit_refresh = saved_hit
        self.assertEqual(calls, [("quote", "600721.SH"),
                                 ("exec", "600721.SH", "stop_loss")])
        self.assertEqual(len(self.placed), 1)
        self.assertEqual(self.placed[0]["price"], 8.43)

    # 锁定 SL/RD 保护腿的低于现价读数输出，便于盘后核对刷新是否生效。
    def test_below_line_readout_for_sl_and_rd(self):
        for kind, short in (("stop_loss", "SL600721"),
                            ("reduce_position", "RD600721")):
            mod._STATE["sent"] = set()
            self.placed[:] = []
            mod._STATE["sell_lines"] = {}
            summary = {"placed": [], "skipped": []}
            mod._run_round_sell_order(self._ctx(), "600721.SH", self._cctx(),
                                      self._sig(kind=kind, short=short),
                                      "20261228", summary, 10.00)
            self.assertEqual(len(self.placed), 1, summary)
            rows = summary.get("sell_price_below_line_pct") or []
            self.assertEqual(len(rows), 1, summary)
            self.assertEqual(rows[0]["short"], short)
            self.assertNotIn("remark_reason", self.placed[0])

    def test_confirm_sell_signature_and_calls_unchanged(self):
        with open(_SRC_PATH, encoding="utf-8") as fh:
            src = fh.read()
        self.assertIn(
            "def _confirm_sell(day, symbol, kind, now, last, rebound=True):",
            src)
        self.assertEqual(src.count("_confirm_sell("), 6)
        self.assertEqual(
            src.count("_confirm_sell(day, symbol, kind, now_ts, last, "
                      "rebound=False)"), 1)
        # Legacy literal call kept in _run_round_sell_order.
        sell_fn = src[src.index("def _run_round_sell_order("):]
        sell_fn = sell_fn[:sell_fn.index("\ndef ")]
        self.assertIn(
            "_apply_sell_price_refresh(ContextInfo, symbol, signal, ctx)",
            sell_fn)
        self.assertIn("_apply_sell_hit_refresh(", sell_fn)
        self.assertLess(sell_fn.index("_apply_sell_hit_refresh("),
                        sell_fn.index("_clamp_sell_price("))


if __name__ == "__main__":
    unittest.main()
