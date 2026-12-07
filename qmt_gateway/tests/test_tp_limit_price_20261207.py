# test_tp_limit_price_20261207.py — §HUANGTAI P2（2026-12-07）卖出限价三级降级。
#
# 事故（002771）：卖单限价落在当日跌停价之外，被柜台直接拒单；000995 则把 tick
# 当限价（16.53）挂出去，价格不在任何"线"上。P2 的边界：
#   ① 盒内精确价（instrument）最优先；
#   ② 否则 tick.prev_close × 已烘板宽；
#   ③ 再否则 tp_plan.prev_close × 已烘板宽；
#   ④ 三级都不可知才拒单（sell_limit_unknown）——**只有**这一种情形拒单。
# 越界一律**夹到边界**，不拒单；ST 先于板宽前缀判断。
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

    def test_tick_prev_falls_back_to_the_baked_board_band(self):
        prev = 10.0
        # main-board 10cm -> 9.9%: [9.51, 10.49]
        got, src = self.mod._clamp_sell_price(_Ctx(), SYM, 10.8, self._ctx(prev=prev))
        self.assertEqual((got, src), (10.49, "tick_prev"))
        got, src = self.mod._clamp_sell_price(_Ctx(), SYM, 9.2, self._ctx(prev=prev))
        self.assertEqual((got, src), (9.51, "tick_prev"))

    def test_baked_prev_close_is_the_last_resort(self):
        self.mod.PARAMS["tp_plan"] = {DAY: {"002771": {"prev_close": 10.0, "limit_pct": 4.9}}}
        got, src = self.mod._clamp_sell_price(_Ctx(), SYM, 11.5, self._ctx(prev=None))
        # ST band 4.9% -> [9.51, 10.49]
        self.assertEqual((got, src), (10.49, "baked_prev"))

    def test_unknown_band_refuses(self):
        got, src = self.mod._clamp_sell_price(_Ctx(), SYM, 10.0, self._ctx(prev=None))
        self.assertEqual((got, src), (None, "none"))

    def test_st_band_is_chosen_before_the_board_prefix(self):
        # 创业板 300 前缀本来是 20cm，但名字带 ST ⇒ 5% 档。
        self.mod.PARAMS["tp_plan"] = {DAY: {"300001": {"prev_close": 10.0, "limit_pct": 4.9}}}
        got, src = self.mod._clamp_sell_price(_Ctx(), "300001.SZ", 10.8, self._ctx(prev=None))
        self.assertEqual((got, src), (10.49, "baked_prev"))

    def test_zero_or_negative_price_is_unknown(self):
        got, src = self.mod._clamp_sell_price(_Ctx({"UpStopPrice": 11.0, "DownStopPrice": 9.0}),
                                              SYM, 0.0, self._ctx(prev=10.0))
        self.assertEqual((got, src), (None, "none"))


if __name__ == "__main__":
    unittest.main()
