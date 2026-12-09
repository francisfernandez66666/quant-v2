# -*- coding: utf-8 -*-
"""§SECTOR-FACTOR 载体侧行为腿（2026-12-08）。

覆盖方案 §9.2 的 12 条：第 7 个个股因子（板块四象限）在盒子里的**弃权纪律**、
四档表、`missing` 归属、出厂值登记、amp 夹取、`build_context` 的回落顺序、
`_sector_of` 的连接键，以及"板块 state 不许动 T 腿量"这条边界。

为什么单独一份文件：这些断言盯的是"从 Go 搬过来之后不能变形"的那几条。写进
test_rules_sizing.py 会让"哪一批改动坏了"在失败信息里读不出来；而它们又必须跑
**真模块**（不是重写一遍公式），否则模板与源码分家时照样绿。
"""

import datetime
import importlib.util
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, GATEWAY)
sys.path.insert(0, HERE)

import rules_sizing as rs            # noqa: E402

_SANDBOX = None


def sandbox_module():
    """跑真构建器产 sandbox 产物再 load（`day_key` 等共享函数由构建器注入）。

    直接 `import qmt_internal_strategy` 会缺 `day_key`（那是构建器从
    `local_executor.py` 合并进 namespace 的共享函数），调用 `build_context`
    会在第一行 NameError —— 这个提醒本身值得留着：**行为腿必须对真产物取证**，
    源码模块只是模板。
    """
    global _SANDBOX
    if _SANDBOX is not None:
        return _SANDBOX
    builder = os.path.join(REPO, "scripts", "build_local_executor.py")
    out_dir = tempfile.mkdtemp()
    proc = subprocess.run([sys.executable, builder, "--target", "sandbox",
                           "--out-dir", out_dir],
                          capture_output=True, text=True, cwd=REPO)
    if proc.returncode != 0:
        raise AssertionError("sandbox build failed: %s"
                             % (proc.stdout + proc.stderr)[-800:])
    path = ""
    for token in proc.stdout.replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    if not path:
        raise AssertionError("sandbox build printed no artifact= line")
    spec = importlib.util.spec_from_file_location("sector_factor_sandbox", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    _SANDBOX = module
    return module


def params(**overrides):
    knobs = dict(rs.SIZING_DEFAULTS)
    knobs.update(overrides)
    return knobs


def sector_ctx(state):
    return {"sector_state": state}


class SectorFactorTest(unittest.TestCase):
    """开关 / 缺数 / 四档 / 空串：全部按"弃权返回 None"处理，绝不给 1.0 或 0。"""

    def test_switch_off_is_none(self):
        p = params(sector_factor_enabled=False)
        self.assertIsNone(rs._sz_sector_factor(p, sector_ctx("offense")))

    def test_switch_on_missing_state_is_none(self):
        p = params(sector_factor_enabled=True)
        self.assertIsNone(rs._sz_sector_factor(p, {}))

    def test_four_states_match_the_go_table(self):
        p = params(sector_factor_enabled=True, sector_factor_amp=0.30)
        self.assertAlmostEqual(rs._sz_sector_factor(p, sector_ctx("offense")), 1.30, places=6)
        self.assertAlmostEqual(rs._sz_sector_factor(p, sector_ctx("overheat")), 1.09, places=6)
        self.assertAlmostEqual(rs._sz_sector_factor(p, sector_ctx("latent")), 1.00, places=6)
        self.assertAlmostEqual(rs._sz_sector_factor(p, sector_ctx("retreat")), 0.70, places=6)

    def test_empty_string_is_not_latent(self):
        # 空串是"没读数"，不是"真中性"（latent 才是真中性）。两者混掉会让
        # 观察期的"非弃权率"虚高，而读面上完全看不出来。
        p = params(sector_factor_enabled=True)
        self.assertIsNone(rs._sz_sector_factor(p, sector_ctx("")))
        self.assertIsNone(rs._sz_sector_factor(p, sector_ctx(None)))

    def test_amp_is_clamped_like_go(self):
        # Go twin (sector_factor.go): amp hard-clamped to [0.05, 0.50] BEFORE
        # 1.0+amp*delta. retreat delta=-1 ⇒ amp=0.01 clamps up to 0.05 (0.95),
        # amp=0.30 stays (0.70), amp=0.90 clamps down to 0.50 (0.50).
        for amp, want in ((0.01, 0.95), (0.30, 0.70), (0.90, 0.50)):
            with self.subTest(amp=amp):
                p = params(sector_factor_enabled=True, sector_factor_amp=amp)
                self.assertAlmostEqual(
                    rs._sz_sector_factor(p, sector_ctx("retreat")), want, places=6)


class StockGroupShapeTest(unittest.TestCase):
    """第 7 项真的在 stock 组里，且弃权时进 missing（抓漏改 names 的形状）。"""

    def test_stock_factors_has_seven_entries(self):
        self.assertEqual(len(rs.stock_factors(params(), {})), 7)

    def test_names_tuple_has_seven_entries_ending_in_sector(self):
        # §9.2 #5：`names` 是 stock_scale 的局部变量（zip 的另一半），只能静态
        # 从函数体里读。它与 factors 必须逐位对齐——names 少一项会让第 7 个
        # 因子在 missing 里永远不出现，而 stock_factors 的长度照样是 7。
        import inspect
        import re
        src = inspect.getsource(rs.stock_scale)
        match = re.search(r"names\s*=\s*\[(.*?)\]", src, re.S)
        self.assertIsNotNone(match, "stock_scale 里找不到 names 列表")
        names = re.findall(r'"([a-z_0-9]+)"', match.group(1))
        self.assertEqual(len(names), 7, "names 必须与 stock 组 7 个因子逐位对齐：%s" % names)
        self.assertEqual(names[-1], "sector")

    def test_abstaining_sector_is_reported_in_missing(self):
        # 开关关 ⇒ 板块弃权 ⇒ stock_scale 的 missing 必须含 "sector"，而且
        # 只有它（其它 6 项在齐全读数下不该弃权）。这一条同时证明 names
        # 第 7 项与 factors 第 7 项对齐（错位会把缺失归到别的维度上）。
        ctx = {
            "quality_weight": 0.8, "confidence": 0.7, "atr": 0.3, "price": 10.0,
            "d1_blocked": False, "flow_ratio_5d": 0.0, "flow_ratio_today": 0.0,
        }
        _scale, missing = rs.stock_scale(params(), ctx)
        self.assertIn("sector", missing)
        self.assertEqual([m for m in missing if m == "sector"], ["sector"])

    def test_sizing_ctx_keys_declares_sector_state(self):
        self.assertIn("sector_state", rs.SIZING_CTX_KEYS)


class FactoryRegistrationTest(unittest.TestCase):
    """出厂开（owner 2026-12-09）+ amp=0.30，且两键都在 SIZING_PARAM_KEYS 里。

    漏登记 ⇒ 构建闸 g9 不把该键纳入声明清单 ⇒ 参数文件缺键不会被拦，
    一路退化成运行期 `_sz_p` 的 KeyError（不是静默走兜底）。
    """

    def test_defaults(self):
        # 出厂开：与 Go DefaultSizingConfig().SectorFactorOn() 同值，`--check` 会逐键对账。
        self.assertIs(rs.SIZING_DEFAULTS["sector_factor_enabled"], True)
        self.assertEqual(rs.SIZING_DEFAULTS["sector_factor_amp"], 0.30)

    def test_both_keys_are_registered(self):
        self.assertIn("sector_factor_enabled", rs.SIZING_PARAM_KEYS)
        self.assertIn("sector_factor_amp", rs.SIZING_PARAM_KEYS)


class BuildContextFallbackTest(unittest.TestCase):
    """§9.2 #9/#10：新票没有 tp_plan，必须由烘表经 sector_map 回落。"""

    DAY = datetime.datetime(2026, 12, 8, 10, 30)
    SYMBOL = "600580.SH"

    class _NoCtx(object):
        """一个既没有行情也没有历史的最小 ContextInfo（只验装配顺序）。"""

    @classmethod
    def setUpClass(cls):
        cls.mod = sandbox_module()

    def _build(self, tp_plan, sector_state, sector_map):
        mod = self.mod
        old = mod.PARAMS
        mod.PARAMS = dict(old)
        mod.PARAMS["tp_plan"] = tp_plan
        mod.PARAMS["sector_state"] = sector_state
        mod.PARAMS["sector_map"] = sector_map
        try:
            return mod.build_context(self._NoCtx(), self.SYMBOL, self.DAY, [], {}, 0.0)
        finally:
            mod.PARAMS = old

    def test_new_name_falls_back_to_the_baked_table(self):
        ctx = self._build(None, {"半导体": "offense"}, {"600580.SH": "半导体"})
        self.assertEqual(ctx["sector_state"], "offense")

    def test_plan_value_wins_over_the_baked_table(self):
        plan = {"20261208": {"600580": {"trend": {"sector": "半导体",
                                                 "sector_state": "retreat"}}}}
        ctx = self._build(plan, {"半导体": "offense"}, {"600580.SH": "半导体"})
        self.assertEqual(ctx["sector_state"], "retreat")

    def test_missing_join_key_keeps_none(self):
        ctx = self._build({"20261208": {"000001": {"trend": {"sector_state": "offense"}}}},
                          {}, {"600580.SH": "半导体"})
        self.assertIsNone(ctx["sector_state"])

    def test_sector_of_accepts_dotted_and_bare(self):
        mod = self.mod
        old = mod.PARAMS
        mod.PARAMS = dict(old)
        mod.PARAMS["sector_map"] = {"600580.SH": "半导体"}
        try:
            self.assertEqual(mod._sector_of("600580.SH"), "半导体")
            self.assertEqual(mod._sector_of("600580"), "半导体")
            mod.PARAMS["sector_map"] = {}
            self.assertIsNone(mod._sector_of("600580.SH"))
        finally:
            mod.PARAMS = old


class TLegBoundaryTest(unittest.TestCase):
    """§9.2 #11：板块 state 只可能微调战略 room，**不许动 T 腿量**。

    用的是真 `rules_t.t_open_qty`（同一份 ctx 只改 sector_state），而不是
    grep 源码——"函数里没有这个词"和"结果不变"是两件事，后者才是行为。
    """

    def test_sector_state_does_not_change_t_quantity(self):
        import rules_t as rt
        import test_rules_t as tr
        base = tr.BASE_PARAMS
        ctx_off = tr.ctx(sector_state="offense")
        ctx_ret = tr.ctx(sector_state="retreat")
        q1, why1 = rt.t_open_qty(base, ctx_off, rt.T_DIR_BUY_FIRST,
                                rt.t_cap_base(base, ctx_off))
        q2, why2 = rt.t_open_qty(base, ctx_ret, rt.T_DIR_BUY_FIRST,
                                rt.t_cap_base(base, ctx_ret))
        self.assertEqual((q1, why1), (q2, why2),
                         "板块 state 改变了 T 腿量（边界被穿透）")


if __name__ == "__main__":
    unittest.main()
