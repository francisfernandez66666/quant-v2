# test_tp_cost_gate_20261207.py — §HUANGTAI P1（2026-12-07）止盈成本闸 + 线价单。
#
# 事故（000995）：Stage-0 止盈腿在 16.53 卖出 1000 股，真实重放成本 ≈16.6934，
# 实亏 ≈−0.98%，却以"止盈"名义记账。两条规则由此落地：
#   ① 止盈卖出必须越过 **成本 + 费用缓冲**（不是"大于零"）；
#   ② 委托价用**线价**（含成本地板），绝不是 tick 现价。
# 本文件跑构建出来的产物（模板对了产物仍可能错）。
import importlib.util
import os
import shutil
import subprocess
import sys
import tempfile
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")
SYM = "000995.SZ"
DAY = "20261207"


def _build(out_dir):
    proc = subprocess.run([sys.executable, BUILDER, "--target", "sandbox", "--out-dir", out_dir],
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


def ctx(**overrides):
    base = {
        "symbol": SYM, "day": DAY, "weekday": 1, "closed_days": [], "hhmm": "10:30",
        "trading_day": True, "last_price": 16.53, "prev_close": 16.80,
        "ref_price": 16.80, "volume_ratio": 2.0, "position_qty": 4000,
        "position_cost": 16.480769, "tp_known": True, "tp_pct": None,
        "tp_peak": 16.90, "tp_stage": 0, "tp_manual": False,
        "tp_dragon_open_no_reseal": None,
    }
    base.update(overrides)
    return base


class TPAccidentTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_tp_cost_gate")
        cls.baked = dict(cls.mod.PARAMS)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.baked)

    def test_replayed_cost_makes_the_accident_a_loss(self):
        """重放成本 16.6934 + tick 16.53 ⇒ 止盈腿弃权（事故形态不许再出单）。"""
        c = ctx(tp_plan_cost=16.693438)
        self.assertIsNone(self.mod.rule_take_profit(self.mod.PARAMS, c))
        # 事故里的"错成本" 16.480769 若仍被当作分母，同一 tick 会变成浮盈 ⇒ 出单。
        # 这里直接证明新实现不再采用它（成本闸按重放值）。
        c2 = ctx(tp_plan_cost=16.693438, position_cost=16.480769)
        self.assertIsNone(self.mod.rule_take_profit(self.mod.PARAMS, c2))

    def test_cost_gate_blocks_inside_the_fee_buffer(self):
        """浮盈 0 与费用缓冲之间：过 profit-only 闸，但过不了成本闸。"""
        # 成本 10.00，现价 10.005（+0.05%）< 地板 10.01；峰值 10.5 回撤 4.7% ≥ 4%。
        c = ctx(last_price=10.005, tp_plan_cost=10.0, position_cost=10.0,
                tp_peak=10.5, position_qty=1000)
        self.assertIsNone(self.mod.rule_take_profit(self.mod.PARAMS, c))
        self.assertEqual(c.get("_tp_gate_reason"), "tp_below_cost")

    def test_cost_gate_off_sells_but_names_it(self):
        """显式关闸仍是旧行为，但读数必须说"这是关闸放行的"，不许伪装成通过。"""
        self.mod.PARAMS["tp_cost_gate_enabled"] = False
        c = ctx(last_price=10.005, tp_plan_cost=10.0, position_cost=10.0,
                tp_peak=10.5, position_qty=1000)
        hit = self.mod.rule_take_profit(self.mod.PARAMS, c)
        self.assertIsNotNone(hit, "gate off must keep the old behaviour")
        self.assertEqual(c.get("_tp_gate_reason"), "tp_cost_gate_off")

    def test_order_price_is_the_line_not_the_tick(self):
        """委托价 = 线价（且不低于成本地板），tick 只用来判"够不够卖"。"""
        # 无战法止盈点：线价 = 峰值 10.5 × (1−4%) = 10.08；tick 10.05 只负责触发。
        c = ctx(last_price=10.05, tp_plan_cost=10.0, position_cost=10.0,
                tp_peak=10.5, position_qty=1000)
        # 隔离 §359 profit-protect 与 §363 hit 报价：本用例只锁旧 4% line 价 = 10.08。
        params = dict(self.mod.PARAMS, tp_profit_protect_enabled=False,
                      tp_sell_hit_enabled=False)
        hit = self.mod.rule_take_profit(params, c)
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(hit["price"], 10.08, places=2)
        self.assertNotAlmostEqual(hit["price"], 10.05, places=2,
                                  msg="tick must never become the resting price")

    def test_stage0_order_price_uses_the_line_above_tick(self):
        # 有战法止盈点 30：线价 = 成本 9.0 × 1.30 = 11.70；tick 11.8 触发。
        c = ctx(last_price=11.8, tp_plan_cost=9.0, position_cost=9.0,
                tp_pct=30, tp_peak=11.9, position_qty=1000)
        params = dict(self.mod.PARAMS, tp_sell_hit_enabled=False)
        hit = self.mod.rule_take_profit(params, c)
        self.assertIsNotNone(hit)
        self.assertAlmostEqual(hit["price"], 11.70, places=2)

    def test_take_profit_clear_is_a_protective_leg_below_cost(self):
        """2026-12-08（W5）：尾随清仓是**保护腿**，浮亏不再一票否决。

        12-07 的裁决约束的是"把亏损卖成止盈"（记账口径与 Stage-0），不是把
        跌破成本后唯一还在的尾随腿一起关掉——那正是 12-08 跌停时"一张牌都没有"的成因。
        参数级回滚：tp_clear_require_profit=true 时恢复 12-07 之前的拦截。
        """
        # peak 10.6 → 回撤 7% 线在 9.858；现价 9.80 已在线下且低于成本 10.0。
        c = ctx(last_price=9.80, tp_plan_cost=10.0, position_cost=10.0,
                tp_peak=10.6, tp_stage=1, position_qty=1000)
        hit = self.mod.rule_take_profit_clear(self.mod.PARAMS, c)
        self.assertIsNotNone(hit, "保护腿在成本下方必须仍然能走")
        self.assertEqual(hit["qty"], 1000)
        # 回滚开关：置 true 即回到"浮亏不卖"的旧行为。
        self.mod.PARAMS["tp_clear_require_profit"] = True
        try:
            c2 = ctx(last_price=9.80, tp_plan_cost=10.0, position_cost=10.0,
                     tp_peak=10.6, tp_stage=1, position_qty=1000)
            self.assertIsNone(self.mod.rule_take_profit_clear(self.mod.PARAMS, c2))
        finally:
            self.mod.PARAMS["tp_clear_require_profit"] = False

    def test_dragon_open_leg_is_exempt(self):
        """龙头开板是 exit-now（不是止盈），任何盈亏下都清——唯一例外。"""
        c = ctx(last_price=8.0, tp_plan_cost=10.0, position_cost=10.0,
                tp_peak=10.1, tp_dragon_open_no_reseal=True, position_qty=1000)
        hit = self.mod.rule_take_profit_clear(self.mod.PARAMS, c)
        self.assertIsNotNone(hit)
        self.assertEqual(hit["qty"], 1000)

    def test_missing_cost_abstains(self):
        c = ctx(last_price=10.5, tp_plan_cost=None, position_cost=None, tp_peak=10.9)
        self.assertIsNone(self.mod.rule_take_profit(self.mod.PARAMS, c))


if __name__ == "__main__":
    unittest.main()
