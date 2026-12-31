# test_tp_profit_protect_arm_20261230.py — D1/D2 止盈保护武装门槛与锁利浮盈守卫（2026-12-30）。
#
# 覆盖：
#   1. 烘参默认：tp_profit_protect_arm_pct=5.0，旧 tp_peak_arm_pct=3.0 仍在；
#   2. 000007 Stage-0：新 arm 5.0 下不再触发；显式回滚 3.0 复现旧保护线 8.18991；
#   3. 000007 Stage-1 锁利：浮亏不锁利（D2 pnl_now > 0），仅浮盈且 <=1.5pp 才兜底；
#   4. arm 缺键/0 回落 tp_peak_arm_pct；总闸关闭一律 None；
#   5. 7% 追踪清仓腿在浮亏时仍触发（只拦锁利兜底）；
#   6. 301600 默认行为不变；000007 两笔时刻默认均不触发。
#
# 规则层测试跑构建出来的沙箱产物（模板 → 产物 → G5 禁裸数字 → ASCII g1），
# 时间/数值全部用固定常量与 UTC+8，不依赖宿主机时区。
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
SYM = "000007.SZ"
DAY = "20261230"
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


def _cn_epoch(h, m, s):
    return datetime(2026, 12, 30, h, m, s, tzinfo=CN).timestamp()


def ctx(**overrides):
    base = {
        "symbol": SYM, "day": DAY, "weekday": 3, "closed_days": [],
        "hhmm": "10:30", "trading_day": True,
        "last_price": 8.03, "prev_close": 8.20, "ref_price": 8.20,
        "volume_ratio": 2.0, "position_qty": 1000,
        "position_cost": 8.02, "tp_plan_cost": 8.02,
        "tp_known": True, "tp_pct": None, "tp_peak": 8.2814,
        "tp_stage": 0, "tp_manual": False,
        "tp_dragon_open_no_reseal": False,
    }
    base.update(overrides)
    return base


class TpProfitProtectArm20261230Test(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_tp_profit_arm_20261230")
        cls.baked = dict(cls.mod.PARAMS)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        # 隔离 §363 hit 报价：本文件只锁判据线与触发语义。
        self.p = dict(self.baked, tp_sell_hit_enabled=False)
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.p)

    # ---- 1. 烘参默认 ------------------------------------------------------
    def test_baked_defaults(self):
        p = self.mod.PARAMS
        self.assertEqual(float(p["tp_profit_protect_arm_pct"]), 5.0)
        self.assertEqual(float(p["tp_peak_arm_pct"]), 3.0)
        self.assertIs(p["tp_profit_protect_enabled"], True)
        self.assertEqual(float(p["tp_profit_lock_pp"]), 1.5)
        self.assertEqual(float(p["tp_profit_giveback_frac_pct"]), 35.0)
        self.assertEqual(float(p["tp_profit_giveback_cap_pp"]), 3.0)
        self.assertIs(p["tp_clear_require_profit"], False)
        self.assertIs(p["tp_rebuy_block"], True)

    # ---- 2. 000007 Stage-0 ------------------------------------------------
    def test_000007_stage0_no_profit_protect_with_new_arm(self):
        c = ctx(last_price=8.03, bid1=8.04, position_qty=1900,
                position_cost=8.02, tp_plan_cost=8.02, tp_peak=8.2814,
                tp_pct=None, tp_stage=0)
        self.assertIsNone(self.mod.rule_take_profit(self.p, c))
        # 显式回滚到旧 arm=3.0 复现 09:56 的 Stage-0 保护线 8.18991。
        p_old = dict(self.p, tp_profit_protect_arm_pct=3.0)
        c2 = ctx(last_price=8.03, bid1=8.04, position_qty=1900,
                 position_cost=8.02, tp_plan_cost=8.02, tp_peak=8.2814,
                 tp_pct=None, tp_stage=0)
        hit = self.mod.rule_take_profit(p_old, c2)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit")
        self.assertEqual(hit["qty"], 900)
        self.assertAlmostEqual(c2["_tp_line_price"], 8.18991, places=4)

    # ---- 3. 000007 Stage-1 锁利 ------------------------------------------
    def test_000007_stage1_lock_blocked_when_underwater(self):
        c = ctx(last_price=8.01, bid1=8.02, position_qty=1000,
                position_cost=8.0248, tp_plan_cost=8.02, tp_peak=8.2814,
                tp_pct=None, tp_stage=1)
        # 新默认 arm 5.0：不触发。
        self.assertIsNone(self.mod.rule_take_profit_clear(self.p, c))
        # 旧 arm 3.0 仍被 D2 的 pnl_now>0 守卫拦截（8.01 对 8.0248 为浮亏）。
        p_old = dict(self.p, tp_profit_protect_arm_pct=3.0)
        c2 = ctx(last_price=8.01, bid1=8.02, position_qty=1000,
                 position_cost=8.0248, tp_plan_cost=8.02, tp_peak=8.2814,
                 tp_pct=None, tp_stage=1)
        self.assertIsNone(self.mod.rule_take_profit_clear(p_old, c2))
        # 仅浮盈时保留锁利兜底：8.04 vs 8.0248 = +0.19%，<=1.5pp。
        c3 = ctx(last_price=8.04, bid1=8.05, position_qty=1000,
                 position_cost=8.0248, tp_plan_cost=8.02, tp_peak=8.2814,
                 tp_pct=None, tp_stage=1)
        hit = self.mod.rule_take_profit_clear(p_old, c3)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit_clear")
        self.assertEqual(hit["qty"], 1000)
        self.assertAlmostEqual(c3["_tp_line_price"], 8.14517, places=4)

    def test_stage1_lock_requires_positive_pnl_with_explicit_values(self):
        base = dict(position_qty=1000, position_cost=10.0, tp_plan_cost=10.0,
                    tp_peak=10.6, tp_pct=None, tp_stage=1)
        p = dict(self.p, tp_profit_giveback_frac_pct=0,
                 tp_profit_giveback_cap_pp=0, tp_profit_lock_pp=1.5)
        # 浮亏 -1%（retr 6.60% < 7%）：pnl_now>0 拦截锁利。
        c1 = ctx(last_price=9.9, bid1=9.91, **base)
        self.assertIsNone(self.mod.rule_take_profit_clear(p, c1))
        # 浮盈 +1% <= 1.5pp：锁利线 10.15 触发。
        c2 = ctx(last_price=10.1, bid1=10.11, **base)
        hit = self.mod.rule_take_profit_clear(p, c2)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit_clear")
        self.assertAlmostEqual(c2["_tp_line_price"], 10.15, places=3)
        # 浮盈 +3% > 1.5pp 且未回撤 7%：不触发。
        c3 = ctx(last_price=10.3, bid1=10.31, **base)
        self.assertIsNone(self.mod.rule_take_profit_clear(p, c3))

    # ---- 4. arm 回退/关闸 --------------------------------------------------
    def test_arm_fallback_zero_or_missing(self):
        base = dict(last_price=8.03, bid1=8.04, position_qty=1900,
                    position_cost=8.02, tp_plan_cost=8.02, tp_peak=8.2814,
                    tp_pct=None, tp_stage=0)
        for val in (0, None):
            p = dict(self.p, tp_profit_protect_arm_pct=val)
            self.assertIsNotNone(self.mod.rule_take_profit(p, ctx(**base)))
        p_missing = dict(self.p)
        p_missing.pop("tp_profit_protect_arm_pct", None)
        self.assertIsNotNone(self.mod.rule_take_profit(p_missing, ctx(**base)))
        # 显式总闸关闭：一律 None。
        p_off = dict(self.p, tp_profit_protect_enabled=False)
        self.assertIsNone(self.mod.rule_take_profit(p_off, ctx(**base)))

    # ---- 5. 7% 追踪腿不受 pnl_now>0 影响 ----------------------------------
    def test_trail_still_fires_below_cost(self):
        p = dict(self.p, tp_profit_protect_arm_pct=5.0,
                 tp_clear_require_profit=False)
        c = ctx(last_price=9.80, bid1=9.81, position_qty=1000,
                position_cost=10.0, tp_plan_cost=10.0, tp_peak=10.6,
                tp_pct=None, tp_stage=1)
        hit = self.mod.rule_take_profit_clear(p, c)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit_clear")
        self.assertAlmostEqual(c["_tp_line_price"], 10.6 * 0.93, places=4)

    # ---- 6. 301600 回归 ----------------------------------------------------
    def test_301600_default_behavior_unchanged(self):
        p = dict(self.baked, tp_sell_hit_enabled=True,
                 tp_profit_protect_enabled=True, tp_profit_lock_pp=0)
        c = ctx(symbol="301600.SZ", last_price=82.68, bid1=82.69,
                position_qty=2600, position_cost=76.85, tp_plan_cost=76.85,
                tp_peak=84.99, tp_pct=None, tp_stage=0)
        hit = self.mod.rule_take_profit(p, c)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["kind"], "take_profit")
        self.assertAlmostEqual(c["_tp_line_price"], 82.6845, places=4)
        self.assertEqual(hit["price"], 82.68)

    # ---- 7. 000007 两笔时刻默认回放 ----------------------------------------
    def test_20261230_default_no_two_orders(self):
        # 固定 UTC+8 墙钟回放三笔时刻（不依赖宿主机时区；值由 CN=+08:00 常量算出）。
        t_0956 = _cn_epoch(9, 56, 43)
        t_1029 = _cn_epoch(10, 29, 10)
        t_pm = _cn_epoch(13, 44, 0)
        self.assertEqual(datetime.fromtimestamp(t_0956, CN).strftime("%H:%M:%S"), "09:56:43")
        self.assertEqual(datetime.fromtimestamp(t_1029, CN).strftime("%H:%M:%S"), "10:29:10")
        # 09:56 Stage-0：default arm 5.0 不触发。
        c1 = ctx(hhmm="09:56", now_ts=t_0956,
                 last_price=8.03, bid1=8.04, position_qty=1900,
                 position_cost=8.02, tp_plan_cost=8.02, tp_peak=8.2814,
                 tp_pct=None, tp_stage=0)
        self.assertIsNone(self.mod.rule_take_profit(self.p, c1))
        # 10:29 Stage-1：浮亏 + retr<7% + arm 5.0 → 不触发。
        c2 = ctx(hhmm="10:29", now_ts=t_1029,
                 last_price=8.02, bid1=8.03, position_qty=1000,
                 position_cost=8.0248, tp_plan_cost=8.02, tp_peak=8.2814,
                 tp_pct=None, tp_stage=1)
        self.assertIsNone(self.mod.rule_take_profit_clear(self.p, c2))
        # 午后回落至 7.81：仍不触发止盈清仓（-4%/-7% 止损腿另测）。
        c3 = ctx(hhmm="13:44", now_ts=t_pm,
                 last_price=7.81, bid1=7.82, position_qty=1000,
                 position_cost=8.0248, tp_plan_cost=8.02, tp_peak=8.2814,
                 tp_pct=None, tp_stage=1)
        self.assertIsNone(self.mod.rule_take_profit_clear(self.p, c3))


if __name__ == "__main__":
    unittest.main()
