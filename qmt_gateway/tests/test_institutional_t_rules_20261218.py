# test_institutional_t_rules_20261218.py — §365 P3 C1/C2 纯函数行为锁与 P0 guard。
#
# C1 T 腿单轮止损判据 / C2 波动自适应点差门槛；P0 既有缺陷未修（动作词表
# 不匹配、close_out 缺字段、seal 未调用、t_anchor_book 缺省）如实锁定。
import ast
import importlib.util
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, GATEWAY)

import rules_t as rt  # noqa: E402


def _load_tests_module():
    path = os.path.join(HERE, "test_rules_t.py")
    spec = importlib.util.spec_from_file_location("t_helpers_20261218", path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


trt = _load_tests_module()


class C1TLegStopTest(unittest.TestCase):
    def _state(self, **pover):
        p = trt.params(**pover)
        c = trt.ctx(fills_today=[trt.fill_row(rt.KIND_BUY_FIRST, qty=1000,
                                              price=10.0)],
                    last_price=10.25)
        return p, c, trt.round_record()

    def test_disabled_keeps_old_behavior(self):
        p, c, rec = self._state()
        action = rt.t_round_state(p, c, rec)
        self.assertEqual(action["action"], rt.ACTION_BALANCE)

    def test_enabled_triggers_close_on_adverse_move(self):
        p, c, rec = self._state(t_leg_stop_enabled=True, t_leg_stop_pct=2.0)
        # buy_first 首腿 10.0 后跌到 9.70 -> fav=-3% <= -2% -> CLOSE/unwound
        c["last_price"] = 9.70
        action = rt.t_round_state(p, c, rec)
        self.assertEqual(action["action"], rt.ACTION_CLOSE)
        self.assertEqual(action["terminal"], rt.T_STATE_UNWOUND)
        self.assertIn("t_leg_stop", action["reason"])

    def test_not_reached_or_forced_or_zero_pct_keeps_old(self):
        p, c, rec = self._state(t_leg_stop_enabled=True, t_leg_stop_pct=5.0)
        c["last_price"] = 9.70  # -3% > -5% => 走常规配对（非 C1 close）
        a = rt.t_round_state(p, c, rec)
        self.assertEqual(a["action"], rt.ACTION_BALANCE)
        self.assertNotIn("t_leg_stop", a["reason"])
        p0, c0, rec0 = self._state(t_leg_stop_enabled=True, t_leg_stop_pct=0.0)
        c0["last_price"] = 9.70
        a0 = rt.t_round_state(p0, c0, rec0)
        self.assertEqual(a0["action"], rt.ACTION_BALANCE)
        self.assertNotIn("t_leg_stop", a0["reason"])
        # force 轮：由既有 force 分支接管，不走 C1 close
        pf, cf, recf = self._state(t_leg_stop_enabled=True, t_leg_stop_pct=1.0,
                                   t_force_unwind_at="10:00")
        cf["hhmm"] = "14:55"
        cf["last_price"] = 9.70
        action = rt.t_round_state(pf, cf, recf)
        self.assertNotIn("t_leg_stop", action["reason"])

    def test_keys_registered(self):
        for key in ("t_leg_stop_enabled", "t_leg_stop_pct"):
            self.assertIn(key, rt.T_PARAM_KEYS)


class C2SpreadVolTest(unittest.TestCase):
    def test_disabled_returns_base(self):
        p = trt.params()
        self.assertEqual(rt._t_effective_spread(p, trt.ctx()), 2.0)

    def test_enabled_mult_and_cap(self):
        p = trt.params(t_spread_vol_enabled=True, t_spread_vol_mult=0.5,
                       t_spread_vol_max_pct=10.0)
        # high 10.5 low 10.0 prev 10 => vol 5% => 2.5 > base 2
        self.assertAlmostEqual(
            rt._t_effective_spread(p, trt.ctx(high=10.5, low=10.0,
                                              prev_close=10.0)), 2.5)
        self.assertAlmostEqual(rt._t_effective_spread(
            p, trt.ctx(high=10.1, low=10.0, prev_close=10.0)), 2.0)
        p_cap = trt.params(t_spread_vol_enabled=True, t_spread_vol_mult=1.0,
                           t_spread_vol_max_pct=3.0)
        self.assertAlmostEqual(rt._t_effective_spread(p_cap, trt.ctx()), 3.0)

    def test_missing_or_bad_readings_fall_back(self):
        p = trt.params(t_spread_vol_enabled=True, t_spread_vol_mult=0.5,
                       t_spread_vol_max_pct=10.0)
        self.assertEqual(rt._t_effective_spread(p, trt.ctx(high=None)), 2.0)
        self.assertEqual(rt._t_effective_spread(p, trt.ctx(prev_close=0.0)), 2.0)
        self.assertEqual(rt._t_effective_spread(p, trt.ctx(high=9.0, low=10.0)), 2.0)
        p_zero = trt.params(t_spread_vol_enabled=True, t_spread_vol_mult=0.0,
                            t_spread_vol_max_pct=10.0)
        self.assertEqual(rt._t_effective_spread(p_zero, trt.ctx()), 2.0)

    def test_t_round_state_uses_effective_spread(self):
        p = trt.params(t_spread_vol_enabled=True, t_spread_vol_mult=0.5,
                       t_spread_vol_max_pct=10.0)
        # high 10.6 / low 10.0 / prev 10 => vol 6% => gate 3.0；fav = 2.5 < 3 => HOLD
        c = trt.ctx(fills_today=[trt.fill_row(rt.KIND_BUY_FIRST, qty=1000,
                                              price=10.0)],
                    last_price=10.25, high=10.6, low=10.0, prev_close=10.0)
        action = rt.t_round_state(p, c, trt.round_record())
        self.assertEqual(action["action"], rt.ACTION_HOLD)
        self.assertIn("spread_not_met", action["reason"])
        self.assertIn("3.00%", action["reason"])

    def test_keys_registered(self):
        for key in ("t_spread_vol_enabled", "t_spread_vol_mult",
                    "t_spread_vol_max_pct"):
            self.assertIn(key, rt.T_PARAM_KEYS)


class P0GuardTest(unittest.TestCase):
    """P0 已修（2026-12-19）：别名/close 字段/seal/重建/激活字段链已接线，C1/C2 默认仍关。"""

    def _strategy_src(self):
        with open(os.path.join(GATEWAY, "qmt_internal_strategy.py"),
                  encoding="utf-8") as fh:
            return fh.read()

    def _rules_src(self):
        with open(os.path.join(GATEWAY, "rules_t.py"), encoding="utf-8") as fh:
            return fh.read()

    # 中文：T P0 新契约——动作别名五类映射与 _apply_t_action/_run_t 接线。
    def test_action_vocabulary_aliases_wired(self):
        src = self._strategy_src()
        start = src.index("def _t_action_kind(")
        end = src.index("\ndef ", start + 10)
        alias_body = src[start:end]
        for token in ('"open_leg"', '"balance_leg"', '"close_out"',
                      '"cancel_stale"', '"hold"', '"open"', '"balance"',
                      '"close"', '"cancel"'):
            self.assertIn(token, alias_body)
        apply_start = src.index("def _apply_t_action(")
        apply_end = src.index("\ndef ", apply_start + 10)
        apply_body = src[apply_start:apply_end]
        self.assertIn("_t_action_kind(", apply_body)
        run_t = src[src.index("def _run_t("):]
        self.assertIn("_t_action_kind(act.get(\"action\")) == \"hold\"", run_t)

    def test_close_order_fields_and_seal_wired(self):
        rules_src = self._rules_src()
        self.assertIn('"close_order": True', rules_src)
        self.assertIn('KIND_CLOSE_OUT', rules_src)
        self.assertIn("sealed=None", rules_src)
        strat = self._strategy_src()
        self.assertIn("book.seal(", strat)
        self.assertIn('"t_sealed"', strat)
        self.assertIn("_t_close_resend_allowed(", strat)

    def test_activation_fields_wired(self):
        strat = self._strategy_src()
        self.assertIn("no_provable_anchor", strat)
        self.assertIn("t_macro_age", strat)
        self.assertIn("market_state_age_sec", strat)
        with open(os.path.join(REPO, "internal", "engine", "funds_today.go"),
                  encoding="utf-8") as fh:
            funds = fh.read()
        self.assertIn("tRegimeFundsFields", funds)
        self.assertIn("f.MarketState, f.MarketStateAgeSec", funds)
        with open(os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py"),
                  encoding="utf-8") as fh:
            hr = fh.read()
        self.assertIn("3600.0", hr)

    def test_static_params_keep_anchor_runtime_and_c1c2_off(self):
        import json
        with open(os.path.join(GATEWAY, "local_executor_params.json"),
                  encoding="utf-8") as fh:
            p = json.load(fh)["params"]
        self.assertNotIn("t_anchor_book", p)
        self.assertEqual(p["t_macro"], {})
        self.assertIs(p["t_leg_stop_enabled"], False)
        self.assertIs(p["t_spread_vol_enabled"], False)


if __name__ == "__main__":
    unittest.main()
