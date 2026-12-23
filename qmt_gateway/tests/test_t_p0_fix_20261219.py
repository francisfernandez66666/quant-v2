# test_t_p0_fix_20261219.py — S2 T 层 P0 修复行为锁（2026-12-19）。
#
# 覆盖 §3.6.2/§3.6.3：
#   1. 动作别名 `_t_action_kind` 全映射 + `_apply_t_action` 识别 rules_t 长词表；
#   2. 撤单 detail 三种形状 + 缺 id 记 cancel_no_order_id；
#   3. close_out 下单（C1 buy_first/sell_first、CHASED 追回 XS）与 seal-only；
#   4. `book.seal` 写入 `_STATE["t_sealed"]`、`hold+terminal` 先封账；
#   5. `rebuild_from` 第 4 参 sealed 旧 3 参兼容、close 成交重建 UNWOUND、DONE 优先、
#      跨日 sealed 不生效、KIND_CLOSE_OUT 聚合；
#   6. `_t_close_resend_allowed` 撤单无成交可重发/在途或成交拒发/表不可读拒发；
#   7. 静态默认值 C1/C2 仍关闭。
import copy
import importlib.util
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, GATEWAY)

import rules_t as rt  # noqa: E402

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_t_p0_20261219", os.path.join(GATEWAY, "qmt_internal_strategy.py"))
mod = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(mod)


def _load_tests_module():
    path = os.path.join(HERE, "test_rules_t.py")
    spec = importlib.util.spec_from_file_location("t_helpers_20261219", path)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


trt = _load_tests_module()


class FakeContext(object):
    def __init__(self, ticks=None):
        self._ticks = ticks or {}

    def get_full_tick(self, symbols):
        return {s: dict(self._ticks.get(s, {})) for s in symbols}

    # SELL-PRICE-REFRESH 2026-12-23: T sell legs now clamp to the board band,
    # so the fake client exposes today's instrument limits.
    def get_instrument_detail(self, code):
        return {"UpStopPrice": 11.0, "DownStopPrice": 9.0}


class FakeBook(object):
    def __init__(self, ok=True, why=""):
        self.ok = ok
        self.why = why
        self.sealed = []

    def seal(self, round_id, terminal, reason=""):
        self.sealed.append((round_id, terminal, reason))
        return self.ok, self.why


class _StateCase(unittest.TestCase):
    def setUp(self):
        self._saved_state = copy.deepcopy(mod._STATE)
        mod._STATE["sent"] = set()
        mod._STATE["t_sealed"] = {}
        mod._STATE["t_sealed_day"] = ""
        self._saved_place = mod._place
        self._saved_cancel = mod._cancel
        self._saved_live_orders = mod._live_orders
        # 模板源不含 builder 注入的 normalize_tick；直载测试补一个最小桩。
        self._had_norm = hasattr(mod, "normalize_tick")
        self._saved_norm = getattr(mod, "normalize_tick", None)
        mod.normalize_tick = lambda symbol, entry: dict(entry, symbol=symbol)

    def tearDown(self):
        mod._place = self._saved_place
        mod._cancel = self._saved_cancel
        mod._live_orders = self._saved_live_orders
        if self._had_norm:
            mod.normalize_tick = self._saved_norm
        else:
            delattr(mod, "normalize_tick")
        mod._STATE.clear()
        mod._STATE.update(self._saved_state)

    def _new_summary(self):
        return {"placed": [], "cancelled": [], "skipped": [], "reason": ""}

    def _new_actions(self):
        return {"open": 0, "balance": 0, "cancel": 0, "close": 0, "hold": 0}

    def _patch_place(self, ok=True, why="ok"):
        calls = []

        def fake(Ctx, sig):
            calls.append(dict(sig))
            return ok, why

        mod._place = fake
        return calls

    def _patch_cancel(self, ok=True, why="ok"):
        calls = []

        def fake(Ctx, oid):
            calls.append(str(oid))
            return ok, why

        mod._cancel = fake
        return calls


# 中文：_t_action_kind 五类动作别名映射（hold/open/balance/close/cancel）。
class ActionKindTest(unittest.TestCase):
    def test_full_alias_mapping(self):
        k = mod._t_action_kind
        self.assertEqual(k("hold"), "hold")
        self.assertEqual(k(None), "hold")
        self.assertEqual(k(""), "hold")
        self.assertEqual(k("open_leg"), "open")
        self.assertEqual(k("open"), "open")
        self.assertEqual(k("balance_leg"), "balance")
        self.assertEqual(k("balance"), "balance")
        self.assertEqual(k("close_out"), "close")
        self.assertEqual(k("close"), "close")
        self.assertEqual(k("cancel_stale"), "cancel")
        self.assertEqual(k("cancel"), "cancel")
        self.assertIsNone(k("mystery"))
        self.assertIsNone(k("OPEN_LEG"))


# 中文：_apply_t_action 行为测试（别名/撤单 detail/close 下单 vs seal-only/去重重发）。
class ApplyActionTest(_StateCase):
    def test_rules_t_long_vocabulary_never_unknown(self):
        calls = self._patch_place()
        cctx = FakeContext({"600000.SH": {"last_price": 10.0}})
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        for i, (action, side, qty, short) in enumerate([
                ("open_leg", "buy", 100, "TB600000"),
                ("balance_leg", "sell", 100, "TS600000")]):
            act = {"action": action, "qty": qty, "side": side, "short_code": short}
            mod._apply_t_action(cctx, act, None, "600000.SH", "20261104", summary,
                                actions, skips)
        self.assertEqual(actions["open"], 1)
        self.assertEqual(actions["balance"], 1)
        self.assertNotIn("unknown_action", skips)
        self.assertEqual([(c["side"], c["short_code"]) for c in calls],
                         [("buy", "TB600000"), ("sell", "TS600000")])
        self.assertIn(("20261104", "600000.SH", "TB600000"), mod._STATE["sent"])

    def test_hold_and_unknown_action(self):
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        mod._apply_t_action(FakeContext(), {"action": "hold", "reason": "wait"},
                            None, "600000.SH", "20261104", summary, actions, skips)
        mod._apply_t_action(FakeContext(), {"action": "mystery"},
                            None, "600000.SH", "20261104", summary, actions, skips)
        self.assertEqual(actions["hold"], 1)
        self.assertEqual(skips.get("wait"), 1)
        self.assertEqual(skips.get("unknown_action"), 1)

    def test_hold_with_terminal_seals_first(self):
        cctx = FakeContext()
        book = FakeBook()
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        rnd = {"id": "t0:600000.SH:buy_first:20261104:1", "day": "20261104"}
        mod._apply_t_action(cctx, {"action": "hold", "terminal": rt.T_STATE_DONE,
                                   "reason": "legs_matched"},
                            rnd, "600000.SH", "20261104", summary, actions, skips,
                            book=book)
        self.assertEqual(book.sealed, [("t0:600000.SH:buy_first:20261104:1",
                                       rt.T_STATE_DONE, "legs_matched")])
        self.assertIn("t0:600000.SH:buy_first:20261104:1", mod._STATE["t_sealed"])
        self.assertEqual(actions["hold"], 1)
        self.assertEqual(actions["close"], 0)

    # 中文：撤单 detail 四种形状都能取到 order_id；缺 id 记 cancel_no_order_id 不静默。
    def test_cancel_detail_shapes_and_missing_id(self):
        calls = self._patch_cancel()
        cctx = FakeContext()
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        for detail in ({"order": {"order_id": "O1"}, "age_sec": 999},
                       {"order_id": "O2"},
                       {"orders": [{"order_id": "O3"}]},
                       {"order_id": "O4"}):
            act = {"action": "cancel_stale", "detail": detail}
            mod._apply_t_action(cctx, act, None, "600000.SH", "20261104", summary,
                                actions, skips)
        mod._apply_t_action(cctx, {"action": "cancel_stale", "detail": {}},
                            None, "600000.SH", "20261104", summary, actions, skips)
        self.assertEqual(calls, ["O1", "O2", "O3", "O4"])
        self.assertEqual(actions["cancel"], 4)
        self.assertEqual(skips.get("cancel_no_order_id"), 1)

    # 中文：C1 buy_first 平仓走 sell + TC 短码，成交前不封账。
    def test_close_order_buy_first_c1_places_sell_tc(self):
        p = trt.params(t_leg_stop_enabled=True, t_leg_stop_pct=2.0)
        c = trt.ctx(fills_today=[trt.fill_row(rt.KIND_BUY_FIRST, qty=1000, price=10.0)],
                    last_price=9.70)
        act = rt.t_round_state(p, c, trt.round_record())
        self.assertEqual(act["action"], rt.ACTION_CLOSE)
        self.assertTrue(act["detail"]["close_order"])
        self.assertEqual(act["detail"]["side"], "sell")
        self.assertEqual(act["detail"]["short_code"], "TC600000")
        calls = self._patch_place()
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        book = FakeBook()
        mod._apply_t_action(FakeContext({"600000.SH": {"last_price": 9.70}}), act,
                            trt.round_record(), "600000.SH", trt.DAY, summary,
                            actions, skips, book=book)
        self.assertEqual(actions["close"], 1)
        self.assertEqual(book.sealed, [])  # 成交前不封账
        self.assertEqual(len(calls), 1)
        self.assertEqual((calls[0]["side"], calls[0]["qty"], calls[0]["short_code"]),
                         ("sell", 1000, "TC600000"))

    # 中文：C1 sell_first 平仓走 buy + TC 短码（首腿方向镜像）。
    def test_close_order_sell_first_c1_places_buy_tc(self):
        p = trt.params(t_leg_stop_enabled=True, t_leg_stop_pct=2.0)
        c = trt.ctx(fills_today=[trt.fill_row(rt.KIND_SELL_FIRST, qty=1000, price=10.0)],
                    last_price=10.30)
        act = rt.t_round_state(p, c, trt.round_record(direction=rt.T_DIR_SELL_FIRST))
        self.assertEqual(act["action"], rt.ACTION_CLOSE)
        self.assertEqual(act["detail"]["side"], "buy")
        self.assertEqual(act["detail"]["short_code"], "TC600000")
        calls = self._patch_place()
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        mod._apply_t_action(FakeContext({"600000.SH": {"last_price": 10.30}}), act,
                            trt.round_record(direction=rt.T_DIR_SELL_FIRST),
                            "600000.SH", trt.DAY, summary, actions, skips,
                            book=FakeBook())
        self.assertEqual([(c["side"], c["qty"], c["short_code"]) for c in calls],
                         [("buy", 1000, "TC600000")])
        self.assertEqual(actions["close"], 1)

    # 中文：追回（CHASED）平仓走 buy + XS 短码，成交计入 pair_filled。
    def test_chased_close_places_buy_xs(self):
        c = trt.ctx(hhmm="14:55",
                    fills_today=[trt.fill_row(rt.KIND_SELL_FIRST, qty=1000, price=10.0)],
                    last_price=10.35, active_buy_signal_id="sig-2",
                    strategic_allowed_qty=1000)
        act = rt.t_round_state(trt.params(), c,
                               trt.round_record(direction=rt.T_DIR_SELL_FIRST))
        self.assertEqual(act["action"], rt.ACTION_CLOSE)
        self.assertEqual(act["terminal"], rt.T_STATE_CHASED)
        self.assertEqual(act["detail"]["short_code"], "XS600000")
        calls = self._patch_place()
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        mod._apply_t_action(FakeContext({"600000.SH": {"last_price": 10.35}}), act,
                            trt.round_record(direction=rt.T_DIR_SELL_FIRST),
                            "600000.SH", trt.DAY, summary, actions, skips,
                            book=FakeBook())
        self.assertEqual([(c["side"], c["qty"], c["short_code"]) for c in calls],
                         [("buy", 1000, "XS600000")])
        self.assertEqual(actions["close"], 1)

    # 中文：close_order=False 的 close 为 seal-only：不调 _place，只封账并写 t_sealed。
    def test_seal_only_close_never_places(self):
        calls = self._patch_place()
        cctx = FakeContext({"600000.SH": {"last_price": 10.0}})
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        book = FakeBook()
        act = {"action": "close_out", "reason": "ghost_open",
               "terminal": rt.T_STATE_UNWOUND, "detail": {}}
        rnd = {"id": "t0:600000.SH:buy_first:20261104:1", "day": "20261104"}
        mod._apply_t_action(cctx, act, rnd, "600000.SH", "20261104", summary,
                            actions, skips, book=book)
        self.assertEqual(calls, [])
        self.assertEqual(actions["close"], 1)
        self.assertEqual(book.sealed, [("t0:600000.SH:buy_first:20261104:1",
                                       rt.T_STATE_UNWOUND, "ghost_open")])
        self.assertEqual(mod._STATE["t_sealed"]["t0:600000.SH:buy_first:20261104:1"]
                         ["terminal"], rt.T_STATE_UNWOUND)

    def test_seal_failure_only_counts_skip(self):
        self._patch_place()
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        book = FakeBook(ok=False, why="already_sealed:done")
        act = {"action": "close_out", "reason": "ghost_open",
               "terminal": rt.T_STATE_UNWOUND, "detail": {}}
        rnd = {"id": "t0:600000.SH:buy_first:20261104:1", "day": "20261104"}
        mod._apply_t_action(FakeContext(), act, rnd, "600000.SH", "20261104",
                            summary, actions, skips, book=book)
        self.assertEqual(skips.get("already_sealed:done"), 1)
        self.assertEqual(actions["close"], 1)

    def test_incomplete_order_action_kept(self):
        calls = self._patch_place()
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        mod._apply_t_action(FakeContext(), {"action": "open_leg", "side": "", "qty": 0},
                            None, "600000.SH", "20261104", summary, actions, skips)
        self.assertEqual(calls, [])
        self.assertEqual(skips.get("incomplete_action"), 1)

    def test_close_resend_only_after_cancelled_without_fill(self):
        actions, skips, summary = self._new_actions(), {}, self._new_summary()
        cctx = FakeContext({"600000.SH": {"last_price": 10.0}})
        mod._STATE["sent"].add(("20261104", "600000.SH", "TC600000"))
        act = {"action": "close_out", "reason": "t_leg_stop",
               "terminal": rt.T_STATE_UNWOUND,
               "detail": {"close_order": True, "qty": 1000, "side": "sell",
                          "short_code": "TC600000"}}
        # 在途/未成交：拒绝重发
        mod._live_orders = lambda: ([{"short_code": "TC600000", "terminal": False,
                                      "traded": 0.0, "cancel_like": False}], True)
        mod._apply_t_action(cctx, act, None, "600000.SH", "20261104", summary,
                            actions, skips)
        self.assertEqual(skips.get("already_sent"), 1)
        # 表不可读：拒绝
        mod._live_orders = lambda: ([], False)
        mod._apply_t_action(cctx, act, None, "600000.SH", "20261104", summary,
                            actions, skips)
        self.assertEqual(skips.get("already_sent"), 2)
        # 已撤无成交：允许重发
        calls = self._patch_place()
        mod._live_orders = lambda: ([{"short_code": "TC600000", "terminal": True,
                                      "traded": 0.0, "cancel_like": True}], True)
        mod._apply_t_action(cctx, act, None, "600000.SH", "20261104", summary,
                            actions, skips)
        self.assertEqual(len(calls), 1)
        self.assertEqual(actions["close"], 1)
        # 已成交：不再发
        mod._STATE["sent"].add(("20261104", "600000.SH", "TC600000"))
        mod._live_orders = lambda: ([{"short_code": "TC600000", "terminal": True,
                                      "traded": 100.0, "cancel_like": False}], True)
        mod._apply_t_action(cctx, act, None, "600000.SH", "20261104", summary,
                            actions, skips)
        self.assertEqual(len(calls), 1)
        self.assertEqual(skips.get("already_sent"), 3)

    def test_close_resend_matches_only_same_short_code(self):
        mod._live_orders = lambda: ([{"short_code": "TC600001", "terminal": True,
                                      "traded": 0.0, "cancel_like": True}], True)
        self.assertFalse(mod._t_close_resend_allowed("600000.SH", "TC600000"))
        self.assertTrue(mod._t_close_resend_allowed("600000.SH", "TC600001"))


class CloseOutRulesAndRebuildTest(unittest.TestCase):
    def test_close_live_holds_and_never_stacks(self):
        p = trt.params()
        c = trt.ctx(fills_today=[trt.fill_row(rt.KIND_BUY_FIRST, qty=1000, price=10.0)],
                    orders_today=[trt.order_row(rt.KIND_CLOSE_OUT, qty=1000, price=9.9)],
                    last_price=10.3)
        act = rt.t_round_state(p, c, trt.round_record())
        self.assertEqual(act["action"], rt.ACTION_HOLD)
        self.assertIn("close_out_in_flight", act["reason"])

    def test_close_filled_holds_not_repeat(self):
        p = trt.params()
        c = trt.ctx(fills_today=[
            trt.fill_row(rt.KIND_BUY_FIRST, qty=1000, price=10.0),
            trt.fill_row(rt.KIND_CLOSE_OUT, qty=1000, price=10.2)], last_price=10.3)
        act = rt.t_round_state(p, c, trt.round_record())
        self.assertEqual(act["action"], rt.ACTION_HOLD)
        self.assertIn("close_out_filled", act["reason"])

    def test_c1_qty_subtracts_existing_close_fill(self):
        p = trt.params(t_leg_stop_enabled=True, t_leg_stop_pct=2.0)
        c = trt.ctx(fills_today=[
            trt.fill_row(rt.KIND_BUY_FIRST, qty=1000, price=10.0),
            trt.fill_row(rt.KIND_CLOSE_OUT, qty=400, price=9.9)], last_price=9.70)
        act = rt.t_round_state(p, c, trt.round_record())
        self.assertEqual(act["action"], rt.ACTION_CLOSE)
        self.assertEqual(act["detail"]["qty"], 600)
        self.assertEqual(act["qty"], 600)

    def test_rebuild_three_arg_still_compatible(self):
        book = rt.TRoundBook(trt.params())
        rows = [trt.order_row(rt.KIND_BUY_FIRST, traded=1000, terminal=True)]
        rebuilt, unknown = book.rebuild_from(rows, [], day=trt.DAY)
        self.assertEqual(len(rebuilt), 1)
        self.assertEqual(rebuilt[0]["status"], rt.T_STATE_OPEN)
        self.assertEqual(unknown, [])

    def test_rebuild_close_fill_marks_unwound(self):
        book = rt.TRoundBook(trt.params())
        fills = [trt.fill_row(rt.KIND_BUY_FIRST, qty=1000, price=10.0),
                 trt.fill_row(rt.KIND_CLOSE_OUT, qty=1000, price=9.8)]
        rebuilt, unknown = book.rebuild_from([], fills, day=trt.DAY)
        self.assertEqual(len(rebuilt), 1)
        self.assertEqual(unknown, [])
        self.assertEqual(rebuilt[0]["status"], rt.T_STATE_UNWOUND)
        self.assertEqual(rebuilt[0]["terminal"], rt.T_STATE_UNWOUND)
        self.assertEqual(rebuilt[0]["close_filled"], 1000)
        self.assertAlmostEqual(rebuilt[0]["close_price"], 9.8)
        self.assertIsNone(book.open_for("600000.SH", trt.DAY))

    def test_rebuild_partial_close_stays_open(self):
        book = rt.TRoundBook(trt.params())
        fills = [trt.fill_row(rt.KIND_BUY_FIRST, qty=1000, price=10.0),
                 trt.fill_row(rt.KIND_CLOSE_OUT, qty=600, price=9.8)]
        rebuilt, _unknown = book.rebuild_from([], fills, day=trt.DAY)
        self.assertEqual(rebuilt[0]["status"], rt.T_STATE_OPEN)
        self.assertEqual(rebuilt[0]["close_filled"], 600)

    def test_rebuild_done_wins_when_both_pair_and_close(self):
        book = rt.TRoundBook(trt.params())
        fills = [trt.fill_row(rt.KIND_BUY_FIRST, qty=1000, price=10.0),
                 trt.fill_row(rt.KIND_BUY_FIRST_PAIR, qty=1000, price=10.2),
                 trt.fill_row(rt.KIND_CLOSE_OUT, qty=100, price=9.9)]
        rebuilt, _unknown = book.rebuild_from([], fills, day=trt.DAY)
        self.assertEqual(rebuilt[0]["status"], rt.T_STATE_DONE)

    def test_rebuild_sealed_restores_terminal_same_day_only(self):
        book = rt.TRoundBook(trt.params())
        rows = [trt.order_row(rt.KIND_SELL_FIRST, traded=1000, terminal=True)]
        rid = rt.t_round_id("600000.SH", rt.T_DIR_SELL_FIRST, trt.DAY, 1)
        sealed = {rid: {"terminal": rt.T_STATE_CONVERTED, "reason": "no signal",
                        "day": trt.DAY}}
        rebuilt, unknown = book.rebuild_from(rows, [], day=trt.DAY, sealed=sealed)
        self.assertEqual(len(rebuilt), 1)
        self.assertEqual(unknown, [])
        self.assertEqual(rebuilt[0]["status"], rt.T_STATE_CONVERTED)
        self.assertEqual(rebuilt[0]["terminal"], rt.T_STATE_CONVERTED)
        self.assertEqual(rebuilt[0]["unwind_reason"], "no signal")
        # 跨日 sealed 不生效
        book2 = rt.TRoundBook(trt.params())
        sealed_old = {rid: {"terminal": rt.T_STATE_DONE, "reason": "old",
                            "day": "20261103"}}
        rebuilt2, _unknown = book2.rebuild_from(rows, [], day=trt.DAY,
                                                sealed=sealed_old)
        self.assertEqual(rebuilt2[0]["status"], rt.T_STATE_OPEN)

    def test_closed_out_legs_are_aggregated(self):
        p = trt.params()
        c = trt.ctx(fills_today=[trt.fill_row(rt.KIND_CLOSE_OUT, qty=300, price=9.5)])
        legs = rt._legs_of(p, c, trt.round_record())
        self.assertEqual(legs["close_filled"], 300)
        self.assertAlmostEqual(legs["close_price"], 9.5)
        self.assertEqual(legs["close_live"], [])
        self.assertTrue(legs["close_seen"])


class SandboxActivationTest(unittest.TestCase):
    """Sandbox 构建产物：T 激活字段链（t_enabled+anchor+新鲜 macro）能走到 _place。"""

    @classmethod
    def setUpClass(cls):
        import subprocess
        import tempfile
        cls.dir = tempfile.mkdtemp()
        builder = os.path.join(REPO, "scripts", "build_local_executor.py")
        proc = subprocess.run(
            [sys.executable, builder, "--target", "sandbox", "--out-dir", cls.dir],
            capture_output=True, text=True, cwd=REPO)
        if proc.returncode != 0:
            raise AssertionError("sandbox build failed: " + (proc.stdout + proc.stderr)[-800:])
        path = ""
        for tok in proc.stdout.replace("\n", " ").split():
            if tok.startswith("artifact="):
                path = tok.split("=", 1)[1]
        spec = importlib.util.spec_from_file_location("t_p0_sandbox_artifact", path)
        cls.smod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.smod)

    # 中文：每个用例保存/恢复载体 PARAMS 与 _STATE，避免进程内状态串扰。
    def setUp(self):
        m = self.smod
        self._saved_params = dict(m.PARAMS)
        self._saved_state = copy.deepcopy(m._STATE)
        self._saved_place = m._place
        m.PARAMS["t_enabled"] = True
        m.PARAMS["t_signal_codes"] = {"t_buy_first": "TB", "t_sell_first": "XB",
                                      "t_buy_first_pair": "TS", "t_sell_pair": "XS",
                                      "t_close_out": "TC"}
        m.PARAMS["t_anchor_book"] = {
            "600000": {"anchor_price": 10.0, "anchor_source": "first_buy_order"}}
        m.PARAMS["t_macro"] = {"market_scale": 0.7, "index_change_pct": 0.3,
                               "market_state": "range", "market_state_age_sec": 10,
                               "asof_age_sec": 10}
        m._STATE["sent"] = set()
        m._STATE["t_sealed"] = {}
        m._STATE["t_sealed_day"] = ""
        self.places = []
        m._place = lambda Ctx, sig: (self.places.append(dict(sig)) or (True, "ok"))

    def tearDown(self):
        m = self.smod
        m._place = self._saved_place
        m.PARAMS.clear()
        m.PARAMS.update(self._saved_params)
        m._STATE.clear()
        m._STATE.update(self._saved_state)

    # 中文：按给定 t_macro/t_anchor_book 构造一轮 _run_t 并返回读数与摘要。
    def _run(self, macro=None, anchor=None, with_order=True):
        import io
        from contextlib import redirect_stdout
        m = self.smod
        if macro is not None:
            m.PARAMS["t_macro"] = macro
        if anchor is not None:
            m.PARAMS["t_anchor_book"] = anchor
        ctx = FakeContext({"600000.SH": {
            "lastPrice": 10.30, "lastClose": 10.0, "high": 10.40, "low": 9.90,
            "volume": 100000.0, "amount": 1030000.0,
            "askPrice": [10.30], "bidPrice": [10.29]}})
        order = {"remark": "v01-20261116-TB600000", "symbol": "600000.SH",
                 "code": "600000.SH", "status": "FILLED", "terminal": True,
                 "qty": 1000, "traded": 1000, "price": 10.0, "order_time": 0,
                 "day": "20261116"}
        orders = [order] if with_order else []
        summary = {"placed": [], "cancelled": [], "skipped": [], "reason": ""}
        buf = io.StringIO()
        with redirect_stdout(buf):
            from datetime import datetime as _dt
            m._run_t(ctx, _dt(2026, 11, 16, 10, 30),
                     orders,
                     {"600000.SH": {"qty": 2000.0, "cost": 10.0, "can_use": 2000.0}},
                     [], 100000.0, 100000.0, "20261116", summary)
        return buf.getvalue(), summary

    def test_armed_path_reaches_place(self):
        out, summary = self._run()
        self.assertEqual(len(self.places), 1, out)
        self.assertEqual((self.places[0]["side"], self.places[0]["qty"],
                          self.places[0]["short_code"]),
                         ("sell", 1000, "TS600000"))
        self.assertIn("TS600000", summary["placed"])
        self.assertIn("rebuilt=1 unknown=0", out)

    def test_missing_macro_age_fails_closed(self):
        out, summary = self._run(macro={"market_scale": 0.7}, with_order=False)
        self.assertEqual(self.places, [])
        self.assertIn("baked T macro has no age", out)
        self.assertEqual(summary["placed"], [])

    def test_stale_macro_fails_closed(self):
        out, _summary = self._run(macro={"market_scale": 0.7, "asof_age_sec": 901},
                                  with_order=False)
        self.assertEqual(self.places, [])
        self.assertIn("baked T macro is stale", out)

    def test_empty_anchor_fails_closed(self):
        out, _summary = self._run(anchor={})
        self.assertEqual(self.places, [])
        self.assertIn("anchored=0", out)
        self.assertIn("no_provable_anchor", out)


class DefaultsKeepC1C2OffTest(unittest.TestCase):
    def test_static_defaults_zero_and_false(self):
        import json
        with open(os.path.join(GATEWAY, "local_executor_params.json"),
                  encoding="utf-8") as fh:
            p = json.load(fh)["params"]
        self.assertIs(p["t_leg_stop_enabled"], False)
        self.assertEqual(p["t_leg_stop_pct"], 0)
        self.assertIs(p["t_spread_vol_enabled"], False)
        self.assertEqual(p["t_spread_vol_mult"], 0)
        self.assertEqual(p["t_spread_vol_max_pct"], 0)
        # t_anchor_book 与 t_macro 运行态由热更注入，静态底不带
        self.assertNotIn("t_anchor_book", p)
        self.assertEqual(p["t_macro"], {})
        self.assertIs(p["t_enabled"], True)


if __name__ == "__main__":
    unittest.main()
