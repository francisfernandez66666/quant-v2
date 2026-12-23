# -*- coding: utf-8 -*-
"""f253b2d6 遗留：探针订阅四处 per(...) 必须带可调用 callback=_quote_noop。

QMT 2.1.39.1 在 push 时会调用 subscribe_quote 传入的 callback；None 会持续抛
TypeError。本文件用 fake per 记录调用，锁死：
  * _probe_subscribe_tick 主路径与 fallback；
  * _probe_subscribe_1m 主路径与 fallback；
  每次调用都显式带 callback 且可调用、no-op；同时保持幂等（同日只订一次）与只读
  （绝不出现 passorder/cancel）。既有 9/7/8 计数文件不改动。
"""
import ast
import importlib.util
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GW_DIR = os.path.dirname(HERE)
REPO = os.path.dirname(GW_DIR)
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")


class _SubCtx(object):
    def __init__(self, fail_first=False):
        self.calls = []
        self.fail_first = fail_first

    def subscribe_quote(self, *args, **kwargs):
        self.calls.append((args, dict(kwargs)))
        if self.fail_first and len(self.calls) == 1:
            raise TypeError("legacy signature rejected")
        return 21


# 探针 per() 回调回归测试：四条订阅路径都必须显式传可调用 _quote_noop。
class ProbeSubscribeCallbackTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        out = tempfile.mkdtemp()
        proc = subprocess.run(
            [sys.executable, BUILDER, "--target", "sandbox", "--out-dir", out],
            capture_output=True, text=True, cwd=REPO)
        path = ""
        for token in proc.stdout.replace("\n", " ").split():
            if token.startswith("artifact="):
                path = token.split("=", 1)[1]
        if proc.returncode != 0 or not path:
            raise AssertionError("sandbox build failed: %s" % (proc.stdout + proc.stderr)[-800:])
        spec = importlib.util.spec_from_file_location("probe_cb_artifact", path)
        cls.mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.mod)
        cls.path = path
        cls.src = open(path, encoding="utf-8").read()

    def setUp(self):
        self.mod._STATE.pop("probe_subbed", None)
        self.mod._STATE.pop("probe_1m", None)
        self.mod._STATE.setdefault("warned", {})

    def _assert_callbacks(self, calls, n):
        self.assertEqual(len(calls), n)
        for args, kwargs in calls:
            self.assertIn("callback", kwargs, "per() 调用缺 callback: %r" % (args,))
            cb = kwargs["callback"]
            self.assertTrue(callable(cb), "callback 必须可调用: %r" % (cb,))
            self.assertIsNone(cb({"symbol": "000417.SZ"}))

    def test_tick_main_path_passes_callable_callback(self):
        ctx = _SubCtx()
        sub = self.mod._probe_subscribe_tick(ctx, "000417.SZ")
        self.assertEqual(sub, "21")
        self._assert_callbacks(ctx.calls, 1)
        self.assertEqual(ctx.calls[0][0], ("000417.SZ", "tick"))

    def test_tick_fallback_also_passes_callable_callback(self):
        ctx = _SubCtx(fail_first=True)
        sub = self.mod._probe_subscribe_tick(ctx, "000417.SZ")
        self.assertEqual(sub, "21")
        self._assert_callbacks(ctx.calls, 2)
        self.assertEqual(ctx.calls[0][0], ("000417.SZ", "tick"))
        self.assertEqual(ctx.calls[1][0], ("000417.SZ", "tick", "follow"))

    def test_1m_main_path_passes_callable_callback(self):
        ctx = _SubCtx()
        sub = self.mod._probe_subscribe_1m(ctx, "000417.SZ")
        self.assertEqual(sub, "21")
        self._assert_callbacks(ctx.calls, 1)
        self.assertEqual(ctx.calls[0][0], ("000417.SZ", "1m", "follow"))

    def test_1m_fallback_also_passes_callable_callback(self):
        ctx = _SubCtx(fail_first=True)
        sub = self.mod._probe_subscribe_1m(ctx, "000417.SZ")
        self.assertEqual(sub, "21")
        self._assert_callbacks(ctx.calls, 2)
        self.assertEqual(ctx.calls[0][0], ("000417.SZ", "1m", "follow"))
        self.assertEqual(ctx.calls[1][0], ("000417.SZ", "1m"))

    def test_both_probes_are_idempotent_per_day(self):
        ctx = _SubCtx()
        self.mod._probe_subscribe_tick(ctx, "000417.SZ")
        self.mod._probe_subscribe_tick(ctx, "000417.SZ")
        self.assertEqual(len(ctx.calls), 1)
        ctx2 = _SubCtx()
        self.mod._probe_subscribe_1m(ctx2, "000417.SZ")
        self.mod._probe_subscribe_1m(ctx2, "000417.SZ")
        self.assertEqual(len(ctx2.calls), 1)

    def test_tick_error_returns_err_after_both_shapes_attempted(self):
        ctx = _SubCtx(fail_first=True)

        def always_raise(*args, **kwargs):
            ctx.calls.append((args, dict(kwargs)))
            raise TypeError("boom")

        ctx.subscribe_quote = always_raise
        self.assertEqual(self.mod._probe_subscribe_tick(ctx, "000417.SZ"), "err")
        self._assert_callbacks(ctx.calls, 2)

    # 静态 AST 锁：两个探针函数内所有 per() 调用都必须带 callback=_quote_noop。
    def test_static_every_probe_per_call_has_quote_noop_callback(self):
        tree = ast.parse(self.src)
        funcs = {n.name: n for n in tree.body if isinstance(n, ast.FunctionDef)}
        for name in ("_probe_subscribe_tick", "_probe_subscribe_1m"):
            fn = funcs[name]
            per_calls = []
            forbidden = []
            for node in ast.walk(fn):
                if isinstance(node, ast.Call):
                    if isinstance(node.func, ast.Name) and node.func.id == "per":
                        per_calls.append(node)
                    if isinstance(node.func, ast.Name) and node.func.id in (
                            "passorder", "cancel", "_place"):
                        forbidden.append(node.func.id)
            self.assertGreaterEqual(len(per_calls), 2, name)
            self.assertEqual(forbidden, [], "探针必须只读: " + name)
            for call in per_calls:
                kws = {kw.arg: kw.value for kw in call.keywords}
                cb = kws.get("callback")
                self.assertIsInstance(cb, ast.Name,
                                      "每处 per() 必须带 callback=_quote_noop")
                self.assertEqual(cb.id, "_quote_noop")


if __name__ == "__main__":
    unittest.main()
