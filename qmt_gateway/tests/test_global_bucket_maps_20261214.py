# test_global_bucket_maps_20261214.py -- §BUCKETS-MULTITENANT（2026-12-14）行为腿。
#
# 现网事故：朋友账号从空运行态起家，两桶表恒空 ⇒ 载体 sector_bucket_unknown 拒买；
# 止血合并 9726 条只是临时手段。本组锁四件事：
#   ① 生成器的键形态归一：裸 6 位 / 带后缀 / 带前缀都算覆盖；
#   ② 市场级共享产物的读取与**成对**回落（绝不混用两侧来源）；
#   ③ 烘焙期空桶硬闸：池非空而任一表空 ⇒ ABORT，空池合法；
#   ④ 生产链路真的写出共享 JSON，且烘参审计把两键归到 buckets 档。
#
# 纯标准库 + 临时目录：不起服务、不联网、不改仓库内任何运行态文件。
import contextlib
import importlib.util
import io
import json
import os
import pathlib
import sys
import tempfile
import unittest
from unittest import mock

_TESTS_DIR = os.path.dirname(os.path.abspath(__file__))
_ROOT = os.path.join(_TESTS_DIR, "..", "..")


def _load(name, rel_path):
    """按文件路径加载脚本（与 test_hotreload_static_params.py 同法），避免依赖 sys.path。"""
    path = os.path.join(_ROOT, rel_path)
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


gib = _load("global_buckets_gen_test", "scripts/gen_industry_buckets_gz.py")
hr = _load("global_buckets_hotreload_test", "scripts/carrier_hot_reload_gz.py")


class _Died(Exception):
    """替代 die() 的 sys.exit(1)，便于断言 ABORT 原因串。"""


def _die_raise(reason):
    raise _Died(reason)


class TestSymbolKeyShapes(unittest.TestCase):
    """① 任意键形态归一到纯 6 位；`SZ000001` 是本脚本自产形态，必须自认。"""

    def test_symbol_base_shapes(self):
        self.assertEqual(gib.symbol_base("000001"), "000001")
        self.assertEqual(gib.symbol_base("000001.SZ"), "000001")
        self.assertEqual(gib.symbol_base("SZ000001"), "000001")
        self.assertEqual(gib.symbol_base("SH600000"), "600000")
        self.assertEqual(gib.symbol_base(" 300750.SZ "), "300750")
        self.assertEqual(gib.symbol_base("GARBAGE"), "")
        self.assertEqual(gib.symbol_base(None), "")


class TestSharedFileRead(unittest.TestCase):
    """② 共享文件读取 + 成对回落 + 空源保护（源侧一次全挂不许写空全局好表）。"""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="buckets-shared-")
        self.addCleanup(self.tmp.cleanup)
        self.path = os.path.join(self.tmp.name, "local_executor_buckets.json")

    def test_missing_file(self):
        self.assertEqual(hr.read_global_bucket_maps(self.path), ({}, {}))

    def test_broken_json(self):
        with open(self.path, "w", encoding="utf-8") as fh:
            fh.write("{not json")
        self.assertEqual(hr.read_global_bucket_maps(self.path), ({}, {}))

    def test_valid_file(self):
        with open(self.path, "w", encoding="utf-8") as fh:
            json.dump({"industry_map": {"000001": "J"},
                       "concept_map": {"000001": "J"}}, fh)
        ind, con = hr.read_global_bucket_maps(self.path)
        self.assertEqual((len(ind), len(con)), (1, 1))

    def test_shared_wins_as_a_pair(self):
        shared = {"industry_map": {"000001": "J"}, "concept_map": {"000001": "J"}}
        runtime = {"industry_map": {"000002": "R"}, "concept_map": {"000002": "R"}}
        n_ind, n_con, effective = hr.resolve_bucket_maps(runtime, shared)
        self.assertEqual((n_ind, n_con), (1, 1))
        self.assertEqual(effective["industry_map"], shared["industry_map"])
        self.assertEqual(effective["concept_map"], shared["concept_map"])

    def test_half_shared_falls_back_to_runtime_as_a_pair(self):
        """只有 industry 一侧 ⇒ 整体回落，绝不把 shared.industry + runtime.concept 拼起来。"""
        shared = {"industry_map": {"000001": "J"}, "concept_map": {}}
        runtime = {"industry_map": {"000002": "R"}, "concept_map": {"000002": "R"}}
        n_ind, n_con, effective = hr.resolve_bucket_maps(runtime, shared)
        self.assertEqual((n_ind, n_con), (1, 1))
        self.assertEqual(effective["industry_map"], runtime["industry_map"])
        self.assertEqual(effective["concept_map"], runtime["concept_map"])

    # 空源保护：预置一份好表，猴补三源全返空后跑生成器 → 跳过写入且共享文件字节不变，
    # 这样一次上游数据源全挂不会把全局好表清空、把所有账号一起送进空桶硬闸。
    def test_no_rows_keeps_previous_shared_file_byte_identical(self):
        build = pathlib.Path(self.tmp.name)
        (build / "qmt_gateway").mkdir()
        (build / "qmt_gateway" / "local_executor_params.json").write_text(
            json.dumps({"params": {"symbols": ["000001"],
                                   "industry_map": {}, "concept_map": {}}}),
            encoding="utf-8")
        shared_path = build / "qmt_gateway" / "local_executor_buckets.json"
        good = json.dumps({"generated_at": "2026-12-14T00:00:00+08:00",
                           "industry_map": {"000001": "J"},
                           "concept_map": {"000001": "J"}})
        shared_path.write_text(good, encoding="utf-8")
        before = shared_path.read_bytes()
        empty = ({}, "fake")
        out = io.StringIO()
        with mock.patch.object(gib, "src_baostock", return_value=empty), \
             mock.patch.object(gib, "src_em", return_value=empty), \
             mock.patch.object(gib, "src_xq", return_value=empty), \
             mock.patch.object(sys, "argv", ["gib", "--build-dir", str(build)]), \
             contextlib.redirect_stdout(out):
            gib.main()
        self.assertIn("BUCKETS_SHARED_SKIP reason=no_rows keep_previous=1", out.getvalue())
        self.assertEqual(shared_path.read_bytes(), before)


class TestHardGate(unittest.TestCase):
    """③ 池非空而任一表空 ⇒ ABORT；空池是合法状态，不误杀首日/休市。"""

    def setUp(self):
        patcher = mock.patch.object(hr, "die", side_effect=_die_raise)
        self.die = patcher.start()
        self.addCleanup(patcher.stop)

    def test_both_maps_present(self):
        self.assertTrue(hr.assert_bucket_maps_usable(["000001"], 1, 1))
        self.die.assert_not_called()

    def test_industry_empty(self):
        with self.assertRaises(_Died) as ctx:
            hr.assert_bucket_maps_usable(["000001"], 0, 1)
        self.assertIn("buckets_missing:industry=0", str(ctx.exception))

    def test_concept_empty(self):
        with self.assertRaises(_Died) as ctx:
            hr.assert_bucket_maps_usable(["000001"], 1, 0)
        self.assertIn("concept=0", str(ctx.exception))

    def test_empty_pool_allowed(self):
        self.assertTrue(hr.assert_bucket_maps_usable([], 0, 0))
        self.die.assert_not_called()


class TestProducerAndClassification(unittest.TestCase):
    """④ 生产链真的写出三形态共享表；审计来源分档不把共享表误报成 runtime。"""

    def test_producer_writes_all_key_shapes(self):
        tmp = tempfile.TemporaryDirectory(prefix="buckets-produce-")
        self.addCleanup(tmp.cleanup)
        build = pathlib.Path(tmp.name)
        (build / "qmt_gateway").mkdir()
        (build / "qmt_gateway" / "local_executor_params.json").write_text(
            json.dumps({"params": {"symbols": ["000001.SZ", "600000.SH",
                                               "SZ000001", "bad"],
                                   "industry_map": {}, "concept_map": {}}}),
            encoding="utf-8")
        out = io.StringIO()
        with mock.patch.object(gib, "src_baostock",
                               return_value=({"000001": "J", "600000": "J"}, "baostock")), \
             mock.patch.object(gib, "src_em", return_value=({}, "em")), \
             mock.patch.object(gib, "src_xq", return_value=({}, "xq")), \
             mock.patch.object(sys, "argv", ["gib", "--build-dir", str(build)]), \
             contextlib.redirect_stdout(out):
            rc = gib.main()
        self.assertEqual(rc, 0)
        self.assertIn("BUCKETS_RESULT covered=2/2", out.getvalue())
        shared = json.loads((build / "qmt_gateway" /
                             "local_executor_buckets.json").read_text(encoding="utf-8"))
        for key in ("000001", "000001.SZ", "SZ000001",
                    "600000", "600000.SH", "SH600000"):
            self.assertIn(key, shared["industry_map"])
        self.assertEqual(shared["concept_map"], shared["industry_map"])

    def test_params_key_source_buckets(self):
        self.assertEqual(hr._params_key_source("industry_map"), "buckets")
        self.assertEqual(hr._params_key_source("concept_map"), "buckets")

    def test_hotreload_readout_uses_counts_not_dicts(self):
        """回执里 shared 读数必须是条数；字典直接喂 %d 会让每次烘焙 TypeError。"""
        src = pathlib.Path(hr.__file__).read_text(encoding="utf-8")
        self.assertIn("len(_sh_ind), len(_sh_con)", src)
        self.assertNotIn("_bp_ind, _bp_con, _sh_ind, _sh_con))", src)

    def test_params_diff_counts_bucket_source(self):
        """共享桶首次变化必须能进 diff；来源分桶缺零初值会在云端写 diff 时 KeyError。"""
        diff = hr.params_diff({"industry_map": {}, "concept_map": {}},
                              {"industry_map": {"000001": "J"},
                               "concept_map": {"000001": "J"}})
        self.assertEqual(diff["changed_by_source"]["buckets"], 2)
        self.assertEqual(diff["changed_total"], 2)


if __name__ == "__main__":
    unittest.main()
