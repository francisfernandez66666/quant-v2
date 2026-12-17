# test_tp_limit_price_20261207.py — §HUANGTAI P2（2026-12-07）卖出限价三级降级。
#
# 事故（002771）：卖单限价落在当日跌停价之外，被柜台直接拒单；000995 则把 tick
# 当限价（16.53）挂出去，价格不在任何"线"上。P2 的边界：
#   ① 盒内精确价（instrument）最优先；
#   ② 否则 tick.prev_close × 已烘板宽；
#   ③ 再否则 tp_plan.prev_close × 已烘板宽；
#   ④ 三级都不可知才拒单（sell_limit_unknown）——**只有**这一种情形拒单。
# 越界一律**夹到边界**，不拒单。§DRAGON-UPSTOP-FIX 2026-12-17：ST 板宽不再用
# 4.9% 常量假设（ST 实际有 5/10/20/30%），必须由 plan 的 limit_pct 或盒内
# instrument 权威价给出；二者皆无时 fail-closed 返回 (None, "none")。
import importlib.util
import os
import shutil
import subprocess
import sys
import tempfile
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")
SYM = "002771.SZ"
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


class _Ctx(object):
    def __init__(self, detail=None):
        self._detail = detail

    def get_instrument_detail(self, code):
        if self._detail is None:
            raise RuntimeError("no instrument api")
        return dict(self._detail)


class TPLimitPriceTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_tp_limit_price")
        cls.baked = dict(cls.mod.PARAMS)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.baked)
        self.mod.PARAMS["tp_plan"] = None

    def _ctx(self, prev=None):
        return {"day": DAY, "prev_close": prev}

    def test_instrument_bounds_win_and_clamp_both_directions(self):
        ctxinfo = _Ctx({"UpStopPrice": 11.0, "DownStopPrice": 9.0})
        got, src = self.mod._clamp_sell_price(ctxinfo, SYM, 11.5, self._ctx(prev=10.0))
        self.assertEqual((got, src), (11.0, "instrument"))
        got, src = self.mod._clamp_sell_price(ctxinfo, SYM, 8.0, self._ctx(prev=10.0))
        self.assertEqual((got, src), (9.0, "instrument"))
        got, src = self.mod._clamp_sell_price(ctxinfo, SYM, 10.2, self._ctx(prev=10.0))
        self.assertEqual((got, src), (10.2, "instrument"), "inside the band must pass untouched")

    def test_tick_prev_uses_plan_limit_pct_when_no_instrument(self):
        prev = 10.0
        # §DRAGON-UPSTOP-FIX：plan 里权威给出的正数板宽才可用；9.9% -> [9.01, 10.99]
        self.mod.PARAMS["tp_plan"] = {DAY: {"002771": {"limit_pct": 9.9}}}
        got, src = self.mod._clamp_sell_price(_Ctx(), SYM, 11.5, self._ctx(prev=prev))
        self.assertEqual((got, src), (10.99, "tick_prev"))
        got, src = self.mod._clamp_sell_price(_Ctx(), SYM, 8.8, self._ctx(prev=prev))
        self.assertEqual((got, src), (9.01, "tick_prev"))
        got, src = self.mod._clamp_sell_price(_Ctx(), SYM, 10.2, self._ctx(prev=prev))
        self.assertEqual((got, src), (10.2, "tick_prev"))

    def test_baked_prev_close_is_the_last_resort(self):
        self.mod.PARAMS["tp_plan"] = {DAY: {"002771": {"prev_close": 10.0, "limit_pct": 4.9}}}
        got, src = self.mod._clamp_sell_price(_Ctx(), SYM, 11.5, self._ctx(prev=None))
        # plan-supplied 4.9% band -> [9.51, 10.49]
        self.assertEqual((got, src), (10.49, "baked_prev"))

    def test_unknown_band_refuses(self):
        got, src = self.mod._clamp_sell_price(_Ctx(), SYM, 10.0, self._ctx(prev=None))
        self.assertEqual((got, src), (None, "none"))

    def test_no_plan_and_no_instrument_refuses_without_st_fallback(self):
        # §DRAGON-UPSTOP-FIX：旧 `t_limit_pct_st` 兜底已删；有 prev_close 但无
        # plan 板宽、无 instrument 时必须拒单，不得偷偷按 4.9% 夹价。
        self.assertNotIn("t_limit_pct_st", self.mod.PARAMS)
        got, src = self.mod._clamp_sell_price(_Ctx(), SYM, 10.8, self._ctx(prev=10.0))
        self.assertEqual((got, src), (None, "none"))

    def test_st_name_without_plan_band_refuses(self):
        # 创业板 300 前缀是 20cm，ST 票不能再按固定 4.9% 假设；plan limit_pct=None ⇒ 拒单。
        self.mod.PARAMS["tp_plan"] = {DAY: {"300001": {
            "prev_close": 10.0, "limit_pct": None}}}
        got, src = self.mod._clamp_sell_price(_Ctx(), "300001.SZ", 10.8,
                                              self._ctx(prev=10.0))
        self.assertEqual((got, src), (None, "none"))

    def test_zero_or_negative_price_is_unknown(self):
        got, src = self.mod._clamp_sell_price(_Ctx({"UpStopPrice": 11.0, "DownStopPrice": 9.0}),
                                              SYM, 0.0, self._ctx(prev=10.0))
        self.assertEqual((got, src), (None, "none"))


if __name__ == "__main__":
    unittest.main()
