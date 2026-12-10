#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§5.4 `order_amount_cap = 0` 行为腿（CLOUD-BOX-UNIFY ITEM-4，2026-12-10）。

单笔金额帽 `order_amount_cap` 从"20000"改成"0 = 关闭"。这是本仓最高频的
「0 值陷阱」：参数改成了 0、判据没跟着改，`amount <= cap` 就变成"任何金额都超帽"
——全天一笔都发不出去，而读面上只看到一个空列表，没有任何报错。

本文件把这一条链**每一层**都钉住（四层判据 + 主链 + 在途占款）：

  1. 规则层 `local_executor.rule_amount_cap_ok` / `rule_buy_amount`；
  2. 因子侧 `rules_factor.entry_amount`（独立的第二份取 min）；
  3. 定权侧 `rules_sizing.buy_size_caps`（第三份，交给 `sizing_cap`）；
  4. 主链 `qmt_internal_strategy.sizing_cap` 不因帽关而误报 `hard_cap_below_floor`；
  5. 在途占款脱钩：帽归零后 `_pending_buy_rows` 的 size_unknown 行仍按
     `pending_reserve_amount`（默认 3 万）占款，不许塌成 0（ITEM-4 的解耦）。
  外加一条负锁：source 里若把 `rule_amount_cap_ok` 的 `cap <= zero` 短路删掉，
  本文件当场红——证明"参数改 0 + 旧判据"这个组合被真的挡住了。

English: behaviour locks for the 2026-12-10 ruling that `order_amount_cap = 0`
means OFF (not "the tightest cap"), across all four judgement layers plus the
main sizing chain and the decoupled pending-order reservation.
"""

import os
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GW_DIR = os.path.dirname(HERE)
REPO = os.path.dirname(GW_DIR)
sys.path.insert(0, GW_DIR)

import local_executor as lex  # noqa: E402
import rules_factor as rf  # noqa: E402
import rules_sizing as rs  # noqa: E402

# 与 test_internal_strategy_sandbox.py 同款：真跑构建器，拿产物模块。
sys.path.insert(0, HERE)
from test_internal_strategy_sandbox import build_sandbox, load_module  # noqa: E402


def lex_params(**overrides):
    """载体 PARAMS 的副本（规则层读它）。"""
    out = dict(lex.PARAMS)
    out.update(overrides)
    return out


def lex_ctx(**overrides):
    """规则层 ctx（与 test_local_executor 同口径的交易日读数）。"""
    base = {
        "symbol": "600000.SH",
        "day": "20261210",
        "weekday": 3,
        "closed_days": [],
        "hhmm": "10:15",
        "trading_day": True,
        "last_price": 10.0,
        "prev_close": 10.0,
        "volume": 1000000.0,
        "volume_ratio": 2.0,
        "available_cash": 50000.0,
        "daily_buy_total": 0.0,
    }
    base.update(overrides)
    return base


def sizing_params(**overrides):
    """定权链参数（SIZING_DEFAULTS 的副本）。"""
    knobs = dict(rs.SIZING_DEFAULTS)
    knobs.setdefault("side_policy_enabled", False)
    knobs.update(overrides)
    return knobs


def sizing_ctx(**overrides):
    """定权链 ctx：无盲区，只有三个金额读数（buy_size_caps 只读这几个）。"""
    ctx = {
        "emotion_phase": "start",
        "index_change_pct": 0.5,
        "advancers": 1000,
        "decliners": 500,
        "total_asset": 100000.0,
        "available_cash": 50000.0,
        "daily_buy_total": 0.0,
        "positions_live": [],
        "pending_buys": [],
        "t_buy_leg_value": 0.0,
        "t_sell_leg_value": 0.0,
    }
    ctx.update(overrides)
    return ctx


def rule_amount_cap_source():
    """把 `rule_amount_cap_ok` 的函数体从源码里切出来（负锁用）。

    只切这一个函数、不切整段：整段里别的规则也会有 `zero_amount`，
    拿整段判会让"这条短路被删了"照样命中别处的字面量（本仓踩过的假绿形状）。
    """
    with open(os.path.join(GW_DIR, "local_executor.py"), "r", encoding="utf-8") as fh:
        text = fh.read()
    head = text.find("def rule_amount_cap_ok(")
    if head < 0:
        raise AssertionError("rule_amount_cap_ok 不见了")
    tail = text.find("\ndef ", head + 1)
    if tail < 0:
        tail = len(text)
    return text[head:tail]


# ---------------------------------------------------------------------------
# 1. 规则层：0=关，正帽仍拦
# ---------------------------------------------------------------------------

class TestRuleAmountCapOk(unittest.TestCase):
    def test_zero_cap_never_blocks_any_amount(self):
        """0 = 关闭：一分钱不花也算"超帽"是旧判据的形态，这里必须恒允。"""
        params = lex_params(order_amount_cap=0.0)
        # 故意用远超任何合理单笔的金额，保证不是"恰好没超"。
        self.assertTrue(lex.rule_amount_cap_ok(params, 1e12))
        self.assertTrue(lex.rule_amount_cap_ok(params, 0.0))

    def test_positive_cap_still_blocks(self):
        """显式给帽（20000）时判据不许被"0=关"顺手放水。"""
        params = lex_params(order_amount_cap=20000.0)
        self.assertTrue(lex.rule_amount_cap_ok(params, 20000.0))
        self.assertFalse(lex.rule_amount_cap_ok(params, 20000.01))

    def test_source_short_circuits_the_zero_cap(self):
        """负锁：短路必须还在源码里。

        只判运行时会放过"函数体被改成 `amount <= cap and cap!=0` 也能过"这类变形；
        这条钉的是结构——`cap <= params["zero_amount"]` 这一支必须在函数体内。
        """
        body = rule_amount_cap_source()
        self.assertIn('cap <= params["zero_amount"]', body,
                      "rule_amount_cap_ok 的 0=关短路被删了（0 会退回最紧帽）")


# ---------------------------------------------------------------------------
# 2. rule_buy_amount 的取 min 不再把 0 塞进去
# ---------------------------------------------------------------------------

class TestRuleBuyAmount(unittest.TestCase):
    def test_zero_cap_leaves_only_cash(self):
        """帽关 + 日帽关 ⇒ 取 min 只剩可用现金（不是 0 ⇒ None）。"""
        params = lex_params(order_amount_cap=0.0, daily_buy_cap=0.0,
                            min_cash_reserve=0.0, min_order_amount=10000.0)
        amount = lex.rule_buy_amount(params, lex_ctx(available_cash=50000.0))
        self.assertEqual(amount, 50000.0,
                         "0 单笔帽被当成最紧帽参与了 min：一笔都发不出去")

    def test_positive_cap_binds_the_min(self):
        """正帽仍在 min 里生效：现金 50000 / 帽 20000 ⇒ 20000。"""
        params = lex_params(order_amount_cap=20000.0, daily_buy_cap=0.0,
                            min_cash_reserve=0.0, min_order_amount=10000.0)
        amount = lex.rule_buy_amount(params, lex_ctx(available_cash=50000.0))
        self.assertEqual(amount, 20000.0)

    def test_cap_above_cash_does_not_raise_the_amount(self):
        """帽比现金大时仍受现金压顶（帽不是"至少给这么多"）。"""
        params = lex_params(order_amount_cap=80000.0, daily_buy_cap=0.0,
                            min_cash_reserve=0.0, min_order_amount=10000.0)
        amount = lex.rule_buy_amount(params, lex_ctx(available_cash=50000.0))
        self.assertEqual(amount, 50000.0)


# ---------------------------------------------------------------------------
# 3. 因子侧 entry_amount（第二份独立取 min）
# ---------------------------------------------------------------------------

class TestEntryAmount(unittest.TestCase):
    def _params(self, **overrides):
        knobs = dict(rf.PARAMS_TEMPLATE)
        knobs.update(overrides)
        return knobs

    def test_zero_cap_does_not_zero_the_amount(self):
        params = self._params(order_amount_cap=0.0, daily_buy_cap=0.0,
                              min_cash_reserve=0.0, min_order_amount=10000.0,
                              zero_amount=0.0)
        amount = rf.entry_amount(params, {"available_cash": 50000.0,
                                          "daily_buy_total": 0.0})
        self.assertEqual(amount, 50000.0)

    def test_positive_cap_binds(self):
        params = self._params(order_amount_cap=20000.0, daily_buy_cap=0.0,
                              min_cash_reserve=0.0, min_order_amount=10000.0,
                              zero_amount=0.0)
        amount = rf.entry_amount(params, {"available_cash": 50000.0,
                                          "daily_buy_total": 0.0})
        self.assertEqual(amount, 20000.0)


# ---------------------------------------------------------------------------
# 4. 定权侧 buy_size_caps：0 ⇒ None（弃权），正帽 ⇒ 帽值
# ---------------------------------------------------------------------------

class TestBuySizeCaps(unittest.TestCase):
    def test_zero_cap_reads_as_absent(self):
        caps = rs.buy_size_caps(
            sizing_params(order_amount_cap=0.0, daily_buy_cap=0.0,
                          min_cash_reserve=0.0),
            sizing_ctx())
        self.assertIsNone(caps["order_amount_cap"],
                          "0 单笔帽被当成 0 元帽传进了 sizing_cap")
        self.assertIsNone(caps["daily_remaining"])

    def test_positive_cap_is_reported(self):
        caps = rs.buy_size_caps(
            sizing_params(order_amount_cap=20000.0, daily_buy_cap=0.0,
                          min_cash_reserve=0.0),
            sizing_ctx())
        self.assertEqual(caps["order_amount_cap"], 20000.0)


# ---------------------------------------------------------------------------
# 5. 主链 sizing_cap：帽关后能真的出一笔（不是 hard_cap_below_floor）
# ---------------------------------------------------------------------------

class TestSizingCapMainChain(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = build_sandbox(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = load_module(path, "sandbox_order_cap_zero_under_test")

    def setUp(self):
        self.saved = dict(self.mod.PARAMS)

    def tearDown(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.saved)

    def _ctx(self, cash=50000.0):
        return {"available_cash": cash, "daily_buy_total": 0.0,
                "total_asset": 100000.0, "equity": 100000.0}

    def test_zero_cap_lets_the_order_through(self):
        """帽关 + per_trade 5% ⇒ 5000 低于 1 万底线 ⇒ 补足 1 万（不是拒单）。

        若 0 单笔帽被当成最紧帽参与 min，amount 会是 0 ⇒ hard_cap_below_floor。
        断言 reason=="" 与 amount>=1 万，正是"帽真的关了"的形状。
        """
        mod = self.mod
        saved_total = mod._account_total_asset
        mod._account_total_asset = lambda: 100000.0
        try:
            mod.PARAMS.update({
                "sizing_enabled": True, "min_cash_reserve": 0.0,
                "order_amount_cap": 0.0, "daily_buy_cap": 0.0,
                "min_order_amount": 10000.0,
                "per_trade_position_pct": 0.05,
                "per_trade_position_max_pct": 0.05,
                "max_total_position_pct": 1.0,
            })
            amount, reason, note = mod.sizing_cap(self._ctx(), {})
            self.assertEqual(reason, "", "帽关后主链仍然拒单（0 被当成最紧帽？）")
            self.assertIsNotNone(amount)
            self.assertGreaterEqual(amount, 10000.0)
            self.assertTrue(note.startswith("floor_topup:"), note)
        finally:
            mod._account_total_asset = saved_total

    def test_positive_cap_still_shreds_to_the_floor_boundary(self):
        """正帽 2000 且现金充足 ⇒ 仍被最低下单额拒（帽与底线是两把尺）。"""
        mod = self.mod
        saved_total = mod._account_total_asset
        mod._account_total_asset = lambda: 100000.0
        try:
            mod.PARAMS.update({
                "sizing_enabled": True, "min_cash_reserve": 0.0,
                "order_amount_cap": 2000.0, "daily_buy_cap": 0.0,
                "min_order_amount": 10000.0,
                "per_trade_position_pct": 1.0,
                "per_trade_position_max_pct": 1.0,
                "max_total_position_pct": 1.0,
            })
            amount, reason, _note = mod.sizing_cap(self._ctx(), {})
            # 帽 2000 是最紧的帽 ⇒ 补底线时仍被它压住 ⇒ 拒单。
            self.assertIsNone(amount)
            self.assertEqual(reason, "hard_cap_below_floor")
        finally:
            mod._account_total_asset = saved_total


# ---------------------------------------------------------------------------
# 6. 在途占款脱钩：size_unknown 行按 pending_reserve_amount 占款
# ---------------------------------------------------------------------------

class TestPendingReserveDecoupled(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = build_sandbox(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = load_module(path, "sandbox_pending_reserve_under_test")

    def setUp(self):
        self.saved = dict(self.mod.PARAMS)
        self.saved_state = dict(self.mod._STATE.get("open_buys") or {})
        self.mod._STATE["open_buys"] = {}

    def tearDown(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.saved)
        self.mod._STATE["open_buys"] = self.saved_state

    @staticmethod
    def _unknown_size_row():
        # terminal 必须是显式 False：缺键会被当成"非终态未证明"而跳过。
        # side=buy + size_unknown ⇒ 走进占款分支（qty/price 都读不到）。
        return {"symbol": "600001.SH", "side": "buy", "qty": 0.0, "traded": 0.0,
                "price": 0.0, "terminal": False, "size_unknown": True}

    def test_unknown_size_reserves_the_pending_amount(self):
        """帽归零后占款用 pending_reserve_amount（3 万），不是 0、也不是 1 万。"""
        self.mod.PARAMS.update({"order_amount_cap": 0.0,
                                "pending_reserve_amount": 30000.0,
                                "min_order_amount": 10000.0})
        rows = self.mod._pending_buy_rows([self._unknown_size_row()])
        self.assertEqual(len(rows), 1, "一张读不出规模的在途买单被丢掉了")
        self.assertEqual(rows[0]["remain"], 30000.0,
                         "占款塌回了 min_order_amount（帽与占款没脱钩？）")

    def test_missing_pending_amount_falls_back_to_floor(self):
        """pending_reserve_amount 取不到 ⇒ 回落 min_order_amount（仍不许是 0）。"""
        self.mod.PARAMS.update({"order_amount_cap": 0.0,
                                "pending_reserve_amount": 0.0,
                                "min_order_amount": 10000.0})
        rows = self.mod._pending_buy_rows([self._unknown_size_row()])
        self.assertEqual(len(rows), 1)
        self.assertEqual(rows[0]["remain"], 10000.0)


if __name__ == "__main__":
    unittest.main()
