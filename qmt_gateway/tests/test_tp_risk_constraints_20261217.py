# test_tp_risk_constraints_20261217.py — §TP-RISK-CONSTRAINTS 行为锁（2026-12-17）。
#
# 覆盖：
#   1. 烘参默认值（回吐预算 35% / 3.0pp 取小、锁利 1.5pp、总闸 true）；
#   2. Stage-0 回吐预算取小与武装门槛、锁利线、NaN/缺键回旧档语义；
#   3. 301600 案例 golden 与关闭开关后的旧 4% 线对照；
#   4. 观察窗收盘时间预算（分钟窗压缩、保留窗立即确认、11:30 上午边界、
#      反弹闸 vs 强制、缺键告警/0=关、旧 rounds/sec 回滚路径逐字不动）；
#   5. `_confirm_sell` 六参签名、5 处调用与既有锚计数不变。
#
# 规则层测试跑构建出来的沙箱产物（模板 → 产物 → G5 禁裸数字 → ASCII g1）；
# `_confirm_sell` 行为腿直接加载 qmt_internal_strategy.py 源文件并显式注入 PARAMS/_STATE。
import importlib.util
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")
STRATEGY = os.path.join(REPO, "qmt_gateway", "qmt_internal_strategy.py")
SYM = "301600.SZ"
DAY = "20261217"
CN = timezone(timedelta(hours=8))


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


def _load_strategy():
    spec = importlib.util.spec_from_file_location(
        "qmt_strategy_tp_risk_20261217", STRATEGY)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _cn_epoch(h, m, s):
    return datetime(2026, 12, 17, h, m, s, tzinfo=CN).timestamp()


def ctx(**overrides):
    base = {
        "symbol": SYM, "day": DAY, "weekday": 4, "closed_days": [],
        "hhmm": "10:30", "trading_day": True,
        "last_price": 82.68, "prev_close": 84.00, "ref_price": 84.00,
        "volume_ratio": 2.0, "position_qty": 1000,
        "position_cost": 10.0, "tp_plan_cost": 10.0,
        "tp_known": True, "tp_pct": None, "tp_peak": 11.0,
        "tp_stage": 0, "tp_manual": False,
        "tp_dragon_open_no_reseal": False,
    }
    base.update(overrides)
    return base


class TpRiskRuleTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_tp_risk_20261217")
        cls.baked = dict(cls.mod.PARAMS)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        # 隔离 §363 hit 报价：本文件只锁回吐预算/锁利线的判据线语义（line 价）。
        self.p = dict(self.baked, tp_sell_hit_enabled=False)
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.p)

    # ---- 1. 参数真源/派生 -------------------------------------------------
    def test_baked_param_defaults(self):
        p = self.mod.PARAMS
        self.assertIs(p["tp_profit_protect_enabled"], True)
        self.assertAlmostEqual(p["tp_profit_giveback_frac_pct"], 35.0)
        self.assertAlmostEqual(p["tp_profit_giveback_cap_pp"], 3.0)
        self.assertAlmostEqual(p["tp_profit_lock_pp"], 1.5)
        self.assertAlmostEqual(p["sell_confirm_close_reserve_min"], 5.0)
        self.assertIsInstance(p["tp_profit_giveback_frac_pct"], (int, float))
        self.assertIsInstance(p["tp_profit_giveback_cap_pp"], (int, float))
        self.assertIsInstance(p["tp_profit_lock_pp"], (int, float))
        self.assertIsInstance(p["sell_confirm_close_reserve_min"], (int, float))

    # ---- 2. 回吐预算取小 --------------------------------------------------
    def test_giveback_budget_takes_smaller_term(self):
        # cost=10, peak=11 => peak_pnl=10pp; last=10.70 => pnl=7pp, giveback 3pp.
        base = dict(last_price=10.70, position_cost=10.0, tp_plan_cost=10.0,
                    tp_peak=11.0, tp_stage=0)
        # frac-only: budget 3.5pp => line ~10.65 triggers by 10.64, 10.66 abstains.
        frac_only = dict(self.p, tp_profit_giveback_cap_pp=0,
                         tp_profit_lock_pp=0)
        self.assertIsNone(self.mod.rule_take_profit(
            frac_only, ctx(last_price=10.66, **{k: v for k, v in base.items()
                                                if k != "last_price"})))
        hit = self.mod.rule_take_profit(
            frac_only, ctx(last_price=10.64, **{k: v for k, v in base.items()
                                                if k != "last_price"}))
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit")
        self.assertEqual(hit["qty"], 500)
        self.assertAlmostEqual(hit["price"], 10.65, places=3)
        # cap-only: budget 3.0pp => line ~10.70, 10.71 no, 10.69 yes.
        cap_only = dict(self.p, tp_profit_giveback_frac_pct=0,
                        tp_profit_lock_pp=0)
        self.assertIsNone(self.mod.rule_take_profit(
            cap_only, ctx(last_price=10.71, **{k: v for k, v in base.items()
                                               if k != "last_price"})))
        hit = self.mod.rule_take_profit(
            cap_only, ctx(last_price=10.69, **{k: v for k, v in base.items()
                                               if k != "last_price"}))
        self.assertIsNotNone(hit)
        # both default: min(3.5, 3.0) = 3.0 => cap dominates.
        self.assertIsNone(self.mod.rule_take_profit(
            self.p, ctx(last_price=10.71, **{k: v for k, v in base.items()
                                             if k != "last_price"})))
        hit = self.mod.rule_take_profit(
            self.p, ctx(last_price=10.69, **{k: v for k, v in base.items()
                                             if k != "last_price"}))
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(hit["price"], 10.70, places=3)

    def test_giveback_arm_threshold(self):
        # 2026-12-30 D1：profit-protect 武装门槛 tp_profit_protect_arm_pct=5.0。
        # peak 10.49 => peak_pnl 4.9pp < arm 5.0 => no new trigger.
        self.assertIsNone(self.mod.rule_take_profit(
            self.p, ctx(last_price=10.49, position_cost=10.0, tp_plan_cost=10.0,
                        tp_peak=10.49, tp_stage=0)))
        # peak 10.50 => 5.0pp >= arm; budget=min(1.75,3)=1.75pp.
        # last 10.32 => pnl 3.2 <= 3.25 => trigger.
        hit = self.mod.rule_take_profit(
            self.p, ctx(last_price=10.32, position_cost=10.0, tp_plan_cost=10.0,
                        tp_peak=10.50, tp_stage=0))
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit")
        # 显式回滚到旧 arm=3.0：peak 10.30（+3pp）即可触发。
        legacy = dict(self.p, tp_profit_protect_arm_pct=3.0)
        hit_legacy = self.mod.rule_take_profit(
            legacy, ctx(last_price=10.19, position_cost=10.0, tp_plan_cost=10.0,
                        tp_peak=10.30, tp_stage=0))
        self.assertIsNotNone(hit_legacy)
        self.assertEqual(hit_legacy["kind"], "take_profit")
        # 0/缺失同样回落 tp_peak_arm_pct=3.0。
        for val in (0, None):
            fallback = dict(self.p, tp_profit_protect_arm_pct=val)
            self.assertIsNotNone(self.mod.rule_take_profit(
                fallback, ctx(last_price=10.19, position_cost=10.0,
                              tp_plan_cost=10.0, tp_peak=10.30, tp_stage=0)))

    def test_giveback_cap_holds_at_large_peak(self):
        # peak=15 (50pp): budget=min(17.5,3.0)=3.0 => line 14.70.
        self.assertIsNone(self.mod.rule_take_profit(
            self.p, ctx(last_price=14.71, position_cost=10.0, tp_plan_cost=10.0,
                        tp_peak=15.0, tp_stage=0)))
        hit = self.mod.rule_take_profit(
            self.p, ctx(last_price=14.69, position_cost=10.0, tp_plan_cost=10.0,
                        tp_peak=15.0, tp_stage=0))
        self.assertIsNotNone(hit)
        self.assertEqual(hit["qty"], 500)
        self.assertAlmostEqual(hit["price"], 14.70, places=3)

    # ---- 3. 锁利线 Stage 0 / Stage 1 -------------------------------------
    def test_lock_line_stage0(self):
        # peak 10.55（5.5pp >= arm 5.0）且 4% 回撤线 10.128 < 锁利线 10.15。
        p = dict(self.p, tp_profit_giveback_frac_pct=0,
                 tp_profit_giveback_cap_pp=0, tp_profit_lock_pp=1.5)
        self.assertIsNone(self.mod.rule_take_profit(
            p, ctx(last_price=10.16, position_cost=10.0, tp_plan_cost=10.0,
                   tp_peak=10.55, tp_stage=0)))
        hit = self.mod.rule_take_profit(
            p, ctx(last_price=10.14, position_cost=10.0, tp_plan_cost=10.0,
                   tp_peak=10.55, tp_stage=0))
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(hit["price"], 10.15, places=3)

    def test_giveback_line_beats_lock_line(self):
        # peak=10.6 (6pp): giveback line=10.39 > lock line=10.15.
        hit = self.mod.rule_take_profit(
            self.p, ctx(last_price=10.20, position_cost=10.0, tp_plan_cost=10.0,
                        tp_peak=10.6, tp_stage=0))
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(hit["price"], 10.39, places=3)

    def test_lock_line_stage1(self):
        p = dict(self.p, tp_profit_giveback_frac_pct=0,
                 tp_profit_giveback_cap_pp=0, tp_profit_lock_pp=1.5)
        c1 = ctx(last_price=10.20, position_cost=10.0, tp_plan_cost=10.0,
                 tp_peak=10.6, tp_stage=1)
        self.assertIsNone(self.mod.rule_take_profit_clear(p, c1))
        c2 = ctx(last_price=10.14, position_cost=10.0, tp_plan_cost=10.0,
                 tp_peak=10.6, tp_stage=1)
        hit = self.mod.rule_take_profit_clear(p, c2)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit_clear")
        self.assertEqual(hit["qty"], 1000)
        self.assertAlmostEqual(c2["_tp_line_price"], 10.15, places=3)

    def test_lock_loses_to_existing_trail_line(self):
        p = dict(self.p, tp_profit_giveback_frac_pct=0,
                 tp_profit_giveback_cap_pp=0, tp_profit_lock_pp=1.5)
        c = ctx(last_price=9.80, position_cost=10.0, tp_plan_cost=10.0,
                tp_peak=10.6, tp_stage=1)
        hit = self.mod.rule_take_profit_clear(p, c)
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(c["_tp_line_price"], 10.6 * 0.93, places=3)

    # ---- 4. 301600 golden ------------------------------------------------
    def test_301600_golden(self):
        base = dict(position_qty=2600, position_cost=76.85, tp_plan_cost=76.85,
                    tp_peak=84.99, tp_pct=None, tp_stage=0, tp_manual=False,
                    symbol="301600.SZ")
        self.assertIsNone(self.mod.rule_take_profit(
            self.p, ctx(last_price=82.70, **base)))
        hit = self.mod.rule_take_profit(self.p, ctx(last_price=82.68, **base))
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit")
        self.assertEqual(hit["qty"], 1300)
        self.assertAlmostEqual(hit["price"], 82.68, delta=0.02)
        # Disabled => old 4% line (~81.59) only.
        off = dict(self.p, tp_profit_protect_enabled=False)
        self.assertIsNone(self.mod.rule_take_profit(
            off, ctx(last_price=82.68, **base)))
        hit_old = self.mod.rule_take_profit(
            off, ctx(last_price=81.59, **base))
        self.assertIsNotNone(hit_old)
        # Stage 1 does not get the Stage-0 giveback budget.
        st1 = dict(base, tp_stage=1)
        self.assertIsNone(self.mod.rule_take_profit_clear(
            self.p, ctx(last_price=80.78, **st1)))

    # ---- 5. 0/false 回滚 ------------------------------------------------
    def test_protection_rollback_switches(self):
        base = dict(position_qty=2600, position_cost=76.85, tp_plan_cost=76.85,
                    tp_peak=84.99, tp_pct=None, tp_stage=0, tp_manual=False,
                    symbol="301600.SZ", last_price=82.68)
        off = dict(self.p, tp_profit_protect_enabled=False)
        self.assertIsNone(self.mod.rule_take_profit(off, ctx(**base)))
        zeroed = dict(self.p, tp_profit_giveback_frac_pct=0,
                      tp_profit_giveback_cap_pp=0, tp_profit_lock_pp=0)
        self.assertIsNone(self.mod.rule_take_profit(zeroed, ctx(**base)))


class ConfirmSellCloseBudgetTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.mod = _load_strategy()

    def _params(self, **overrides):
        p = {
            "sell_confirm_window_min": 15,
            "sell_confirm_window_cap_min": 30,
            "sell_confirm_window_min_stop_loss": 5,
            "sell_confirm_window_min_take_profit": 10,
            "sell_confirm_window_min_take_profit_clear": 10,
            "sell_confirm_rebound_pct": 0.7,
            "sell_confirm_close_reserve_min": 5,
            "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
        }
        p.update(overrides)
        return p

    def setUp(self):
        self.mod.PARAMS = self._params()
        self.mod._STATE.update({"sell_obs": {}, "sell_obs_day": "",
                                "warned": {}})

    def _call(self, now, last=82.0, kind="take_profit"):
        return self.mod._confirm_sell(DAY, SYM, kind, now, last)

    def test_fires_at_reserve_boundary(self):
        t0 = _cn_epoch(14, 46, 33)
        self.assertFalse(self._call(t0))
        self.assertTrue(self._call(_cn_epoch(14, 47, 1)))
        # Fresh run: at 14:46:47 remaining=313, req=313-300=13s, elapsed=14s.
        self.mod._STATE.update({"sell_obs": {}, "sell_obs_day": "",
                                "warned": {}})
        self.assertFalse(self._call(t0))
        self.assertTrue(self._call(_cn_epoch(14, 46, 47)))

    def test_first_hit_inside_reserve_fires_immediately(self):
        for h, m, s in ((14, 48, 0), (14, 51, 50)):
            self.mod._STATE.update({"sell_obs": {}, "sell_obs_day": "",
                                    "warned": {}})
            self.assertTrue(self._call(_cn_epoch(h, m, s)),
                            "first hit in reserve must not wait for next round")
            self.assertEqual(
                self.mod._STATE["sell_obs"][(DAY, SYM, "take_profit")]["why"],
                "")

    def test_compresses_remaining_window(self):
        t0 = _cn_epoch(14, 46, 33)
        self.assertFalse(self._call(t0))
        self.assertTrue(self._call(_cn_epoch(14, 47, 0)))
        # reserve=0 => old 15-minute window: 14:53:00 still pending.
        self.mod.PARAMS = self._params(sell_confirm_close_reserve_min=0)
        self.mod._STATE.update({"sell_obs": {}, "sell_obs_day": "",
                                "warned": {}})
        self.assertFalse(self._call(t0))
        self.assertFalse(self._call(_cn_epoch(14, 53, 0)))

    def test_uses_each_session_end(self):
        t0 = _cn_epoch(11, 23, 0)
        self.assertFalse(self._call(t0))
        self.assertTrue(self._call(_cn_epoch(11, 27, 1)))
        self.mod._STATE.update({"sell_obs": {}, "sell_obs_day": "",
                                "warned": {}})
        # 11:26:00 is already inside the 5-minute reserve -> immediate.
        self.assertTrue(self._call(_cn_epoch(11, 26, 0)))
        self.mod._STATE.update({"sell_obs": {}, "sell_obs_day": "",
                                "warned": {}})
        # Afternoon: not affected by the morning end; awaits take_profit 10 min.
        self.assertFalse(self._call(_cn_epoch(13, 0, 30)))
        self.assertFalse(self._call(_cn_epoch(13, 10, 29)))
        self.assertTrue(self._call(_cn_epoch(13, 10, 30)))

    def test_rebound_gate_until_forced(self):
        self.mod._STATE.update({"sell_obs": {}, "sell_obs_day": "",
                                "warned": {}})
        self.assertFalse(self._call(_cn_epoch(13, 30, 0), last=10.0))
        # +1% bounce off the 10.0 low: non-reserve => pause, not fire.
        self.assertFalse(self._call(_cn_epoch(13, 30, 10), last=10.10))
        self.assertEqual(
            self.mod._STATE["sell_obs"][(DAY, SYM, "take_profit")]["why"],
            "rebound")
        # Entering the 5-minute reserve forces the exit despite the bounce.
        self.assertTrue(self._call(_cn_epoch(14, 47, 30), last=10.10))
        self.assertEqual(
            self.mod._STATE["sell_obs"][(DAY, SYM, "take_profit")]["why"], "")

    def test_missing_key_is_legacy_with_warning(self):
        self.mod.PARAMS = self._params()
        del self.mod.PARAMS["sell_confirm_close_reserve_min"]
        t0 = _cn_epoch(14, 46, 33)
        self.assertFalse(self._call(t0))
        self.assertFalse(self._call(_cn_epoch(14, 53, 0)))
        self.assertTrue(self.mod._STATE["warned"].get(
            "sell_confirm_close_reserve_cfg"))

    def test_zero_is_off(self):
        self.mod.PARAMS = self._params(sell_confirm_close_reserve_min=0)
        t0 = _cn_epoch(14, 46, 33)
        self.assertFalse(self._call(t0))
        self.assertFalse(self._call(_cn_epoch(14, 53, 0)))

    def test_outside_window_and_malformed_windows_keep_legacy(self):
        # Synthetic epoch 1000.0 is 08:16:40 CN, outside both windows.
        self.assertFalse(self._call(1000.0))
        self.assertTrue(self._call(1900.0))
        self.mod._STATE.update({"sell_obs": {}, "sell_obs_day": "",
                                "warned": {}})
        self.mod.PARAMS = self._params(session_windows=None)
        self.assertFalse(self._call(1000.0))
        self.assertTrue(self._call(1900.0))
        self.mod._STATE.update({"sell_obs": {}, "sell_obs_day": "",
                                "warned": {}})
        self.mod.PARAMS = self._params(session_windows=[["bad"], ["x", "y"]])
        self.assertFalse(self._call(1000.0))
        self.assertTrue(self._call(1900.0))

    def test_legacy_rounds_sec_path_ignores_reserve(self):
        self.mod.PARAMS = {
            "sell_confirm_rounds": 2,
            "sell_confirm_sec": 60,
            "sell_confirm_close_reserve_min": 5,
            "sell_confirm_rebound_pct": 0.7,
            "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
        }
        self.assertFalse(self._call(_cn_epoch(14, 51, 50)))
        # Inside reserve but legacy path still needs 60s, not close_forced.
        self.assertFalse(self._call(_cn_epoch(14, 51, 51)))
        self.assertTrue(self._call(_cn_epoch(14, 52, 51)))


class ConfirmSellAnchorsTest(unittest.TestCase):
    """§359 策略层不可改动锚：_confirm_sell 六参签名、5 处调用与 §255 断点。"""

    def test_signature_calls_and_anchor_counts(self):
        with open(STRATEGY, "r", encoding="utf-8") as fh:
            src = fh.read()
        self.assertIn(
            "def _confirm_sell(day, symbol, kind, now, last, rebound=True):",
            src)
        self.assertEqual(
            src.count("_confirm_sell(day, symbol, kind, now_ts, last"), 5)
        self.assertEqual(
            src.count("_confirm_sell(day, symbol, kind, now_ts, last, "
                      "rebound=False)"), 1)
        body = src.split("def _confirm_sell(", 1)[1].split(
            "\ndef _sell_pending_reason(", 1)[0]
        self.assertEqual(body.count("entry[\"low\"] = low"), 1)
        self.assertEqual(body.count("entry[\"why\"] = \"rebound\""), 1)
        self.assertEqual(body.count("float(reb) > 0"), 1)
        self.assertIn("if capped or close_forced:", body)
        self.assertIn("if close_forced:", body)
        self.assertNotIn("_legacy_position", body)
        self.assertNotIn("if _legacy_position", src.split(
            "def _confirm_sell(", 1)[1].split(
            "\ndef _sell_pending_reason(", 1)[0])


if __name__ == "__main__":
    unittest.main()
