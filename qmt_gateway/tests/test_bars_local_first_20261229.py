# -*- coding: utf-8 -*-
"""§BARS-LOCAL-FIRST（2026-12-29）盒内日 K「本地优先 / precalc 整段兜底」回归锁。

现场实证：2026-12-29 盒端 `data_health bars_coverage=997/1000 precalc=0`，
说明本地日 K 已是主源、烘入 precalc 仅作短序列兜底。本用例锁住三条口径：
  1. 客户端本地日 K 有 ≥20 根时优先采用，precalc 整体不被调用；
  2. 本地读取为空时才由 precalc 整段替换（绝不拼接，避免复权基混接）；
  3. 两者都空时诚实弃权，bars 为空且 bars_cov 计 0。
"""
import importlib.util
import os
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")

# 夹具 A 用类数组列模拟 pandas Series / numpy 数组，验证真实载荷形态
class _Arr(object):
    def __init__(self, values):
        self.values = list(values)

    def __len__(self):
        return len(self.values)

    def __iter__(self):
        return iter(self.values)

    def __getitem__(self, idx):
        return self.values[idx]


class _Ctx(object):
    def __init__(self, bars_payload=None, tick=None):
        self.bars_payload = bars_payload
        self.tick = tick
        self.mde_calls = []

    def get_full_tick(self, codes):
        code = codes[0] if isinstance(codes, (list, tuple)) else codes
        return {code: dict(self.tick or {})}

    def get_instrument_detail(self, code):
        return None

    def get_market_data_ex(self, *args, **kwargs):
        self.mde_calls.append((args, kwargs))
        return self.bars_payload or {}


class BarsLocalFirstTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        # 必须加载真实沙箱产物（模板本身缺构建器注入的共享函数）
        out_dir = tempfile.mkdtemp()
        proc = subprocess.run(
            [sys.executable, BUILDER, "--target", "sandbox", "--out-dir", out_dir],
            capture_output=True, text=True, cwd=REPO)
        if proc.returncode != 0:
            raise AssertionError("sandbox build failed: %s" % (proc.stdout + proc.stderr)[-800:])
        path = ""
        for token in proc.stdout.replace("\n", " ").split():
            if token.startswith("artifact="):
                path = token.split("=", 1)[1]
        if not path:
            raise AssertionError("sandbox build printed no artifact= line")
        cls.dir = out_dir
        spec = importlib.util.spec_from_file_location("bars_local_first_sandbox", path)
        cls.mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.mod)
        import copy
        cls.base_state = copy.deepcopy(cls.mod._STATE)

    @classmethod
    def tearDownClass(cls):
        import shutil
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        # 每组夹具前复位历史载荷缓存与 basis 等状态，防止夹具间污染
        import copy
        self.mod._STATE.clear()
        self.mod._STATE.update(copy.deepcopy(self.base_state))
        self.symbol = "000417"
        self.tick = {"lastPrice": 10.0, "lastClose": 9.9, "open": 9.95,
                     "high": 10.1, "low": 9.9, "volume": 1000,
                     "amount": 10000.0, "askPrice": [10.01],
                     "bidPrice": [10.0]}
        self.moment = datetime(2026, 12, 29, 10, 30, 0)

    def _reset_state(self):
        import copy
        self.mod._STATE.clear()
        self.mod._STATE.update(copy.deepcopy(self.base_state))

    def _call(self, ctx):
        # build_context 六参签名（无 day）
        return self.mod.build_context(ctx, self.symbol, self.moment,
                                      [], {}, 100000.0)

    def test_build_context_prefers_client_bars_precalc_only_fallback(self):
        """三夹具：本地优先 → precalc 整段兜底 → 双空诚实弃权。"""
        mod = self.mod
        symbol = self.symbol
        n_client = 25
        closes = [10.0 + i * 0.01 for i in range(n_client)]
        payload = {symbol: {
            "close": _Arr(closes), "open": _Arr(closes),
            "high": _Arr([c + 0.1 for c in closes]),
            "low": _Arr([c - 0.1 for c in closes]),
            "volume": _Arr([100] * n_client),
            "amount": _Arr([10000.0] * n_client),
        }}

        # 夹具 A：本地类数组日 K ≥20 根，客户端载荷胜出且 precalc 零调用
        ctx_a = _Ctx(payload, self.tick)
        with mock.patch.object(mod, "_precalc_bars", wraps=mod._precalc_bars) as spy:
            built_a = self._call(ctx_a)
            self.assertEqual(spy.call_count, 0)
        self.assertEqual(len(built_a["bars"]), n_client)
        self.assertAlmostEqual(built_a["bars"][0]["close"], closes[0], places=6)
        self.assertEqual(mod._STATE["bars_cov"][symbol], 1)

        # 夹具 B：本地空 → precalc 提供 25 根序列 + 合成今日 bar（整段替换，不拼接）
        self._reset_state()
        rows = [[10000 + i * 10, 9900 + i * 10, 10000 + i * 10, 100, 100000]
                for i in range(25)]
        saved = mod.PARAMS.get("precalc")
        mod.PARAMS["precalc"] = {symbol: {"bars_seq": {"scale": 1000, "rows": rows}}}
        try:
            ctx_b = _Ctx({}, self.tick)
            with mock.patch.object(mod, "_precalc_bars", wraps=mod._precalc_bars) as spy:
                built_b = self._call(ctx_b)
                self.assertEqual(spy.call_count, 1)
            # len(rows) 根历史 + 1 根合成今日 bar
            self.assertEqual(len(built_b["bars"]), len(rows) + 1)
            self.assertIsNone(built_b["bars"][0]["open"])
            self.assertAlmostEqual(built_b["bars"][0]["close"], 10.0, places=6)
            self.assertEqual(mod._STATE["bars_cov"][symbol], 1)
        finally:
            if saved is None:
                mod.PARAMS.pop("precalc", None)
            else:
                mod.PARAMS["precalc"] = saved

        # 夹具 C：两者都空 → 诚实弃权（bars 空 + bars_cov=0）
        self._reset_state()
        ctx_c = _Ctx({}, self.tick)
        with mock.patch.object(mod, "_precalc_bars", wraps=mod._precalc_bars) as spy:
            built_c = self._call(ctx_c)
            self.assertEqual(spy.call_count, 1)
        self.assertEqual(built_c["bars"], [])
        self.assertEqual(mod._STATE["bars_cov"][symbol], 0)


if __name__ == "__main__":
    unittest.main()
