# test_params_diff_20261211.py -- §PARAMS-AUDIT（2026-12-11，方案 PLAN_OPS_MATURITY §2）行为锁。
#
# 这组测试锁的是\"这次烘参到底改了哪几个键 / 事后怎么回到上一版\"这条能力，四条不变量：
#   M1 逐键 diff 必须**分家**计数：changed（两边都在、值不等）/ added / removed 各自独立，
#      且 `changed_total` 恒等于 `len(changed)`（读面靠它判断\"本版有没有改值\"）；
#   M2 来源分档必须把 `live_rules` / `sector_*` / 运行态 / 静态基座四档分开，
#      否则事后分不清\"这次变更是不是板块族整天在抖\"；
#   M3 回滚预览（不带 --apply）必须**一个字节都不写**——预览即改盘是最贵的假动作；
#   M4 回滚 apply 只覆盖**运行态** `local_executor_params.json`（绝不动 `_base.json`）、
#      顶层 `strategy_version` 原地保留（版本号只能由主流程单调 bump）、缺快照直接拒绝。
#
# 这些测试全是纯函数 + 临时目录，不碰任何生产路径。
import importlib.util
import json
import os
import shutil
import tempfile
import unittest

HR_PATH = os.path.join(os.path.dirname(__file__), "..", "..", "scripts",
                       "carrier_hot_reload_gz.py")
spec = importlib.util.spec_from_file_location("hotreload_params_diff_test", HR_PATH)
hr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(hr)


def _write_json(path, doc):
    os.makedirs(os.path.dirname(path) or ".", exist_ok=True)
    with open(path, "w", encoding="utf-8") as fh:
        json.dump(doc, fh, ensure_ascii=False, indent=2)


def _read_json(path):
    with open(path, "r", encoding="utf-8") as fh:
        return json.load(fh)


class TestParamsDiff(unittest.TestCase):
    """M1/M2：纯函数 params_diff 的计数与来源分档。"""

    def test_m1_changed_added_removed_split(self):
        old = {"a": 1, "b": 2, "gone": 9}
        new = {"a": 1, "b": 3, "fresh": 7}
        diff = hr.params_diff(old, new)
        self.assertEqual([c["key"] for c in diff["changed"]], ["b"])
        self.assertEqual(diff["changed"][0]["old"], 2)
        self.assertEqual(diff["changed"][0]["new"], 3)
        self.assertEqual([c["key"] for c in diff["added"]], ["fresh"])
        self.assertEqual([c["key"] for c in diff["removed"]], ["gone"])
        # changed_total 只数\"改值\"，不把新增/删除算进去。
        self.assertEqual(diff["changed_total"], 1)
        self.assertEqual(diff["changed_total"], len(diff["changed"]))

    def test_m1_no_change_is_all_zero(self):
        same = {"a": 1, "b": [1, 2]}
        diff = hr.params_diff(same, dict(same))
        self.assertEqual(diff["changed"], [])
        self.assertEqual(diff["added"], [])
        self.assertEqual(diff["removed"], [])
        self.assertEqual(diff["changed_total"], 0)
        self.assertEqual(sum(diff["changed_by_source"].values()), 0)

    def test_m1_deep_compare_not_identity(self):
        # 字典/列表必须按值深比较：内容相同但对象不同 ⇒ 不算变更。
        diff = hr.params_diff({"t": {"x": 1}}, {"t": {"x": 1}})
        self.assertEqual(diff["changed_total"], 0)
        diff2 = hr.params_diff({"t": [1, 2]}, {"t": [1, 2, 3]})
        self.assertEqual(diff2["changed_total"], 1)

    def test_m2_source_buckets(self):
        self.assertEqual(hr._params_key_source("live_rules"), "live_rules")
        self.assertEqual(hr._params_key_source("sector_map"), "sector")
        self.assertEqual(hr._params_key_source("sector_factor_amp"), "sector")
        # 运行态键取 RUNTIME_PARAM_KEYS 里真实存在的一枚；静态键落到 base。
        runtime_key = sorted(hr.RUNTIME_PARAM_KEYS)[0]
        self.assertEqual(hr._params_key_source(runtime_key), "runtime")
        self.assertEqual(hr._params_key_source("stale_order_sec"), "base")

    def test_m2_by_source_counts_all_three_kinds(self):
        old = {"live_rules": {"a": 1}, "sector_map": {"x": 1}, "gone_static": 1}
        new = {"live_rules": {"a": 2}, "sector_map": {"x": 1}, "new_static": 5}
        diff = hr.params_diff(old, new)
        src = diff["changed_by_source"]
        # live_rules 改值 + sector_map 相等(不计) + 两枚静态键一删一增。
        self.assertEqual(src["live_rules"], 1)
        self.assertEqual(src["sector"], 0)
        self.assertEqual(src["base"], 2)


class TestSnapshotAndDiffFiles(unittest.TestCase):
    """M1/M3 的落盘面：快照与 diff 是两份独立文件，diff 带三个审计锚。"""

    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="params-diff-")
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)

    def test_write_snapshot_roundtrip(self):
        p = hr.write_params_snapshot(self.tmp, "v7-20261211", {"a": 1, "b": 2})
        self.assertTrue(os.path.exists(p))
        doc = _read_json(p)
        self.assertEqual(doc["strategy_version"], "v7-20261211")
        self.assertEqual(doc["params"], {"a": 1, "b": 2})
        # 快照落在 .params 子目录（与产物同生命周期，60 版保留）。
        self.assertEqual(os.path.basename(os.path.dirname(p)), ".params")

    def test_write_diff_has_audit_anchors(self):
        diff, path = hr.write_params_diff(self.tmp, "v6-20261211", "v7-20261211",
                                          "20261211", {"a": 1}, {"a": 2})
        self.assertTrue(os.path.exists(path))
        disk = _read_json(path)
        self.assertEqual(disk["from_version"], "v6-20261211")
        self.assertEqual(disk["to_version"], "v7-20261211")
        self.assertEqual(disk["day"], "20261211")
        self.assertEqual(disk["changed_total"], 1)
        self.assertEqual(diff["changed_total"], 1)


class TestSnapshotRetention(unittest.TestCase):
    """M5：快照目录按版本序号修剪（2026-12-11 生产实测：单份 ~20MB，方案假设的 <1MB 不成立）。

    锁三件事：
      1. 只留最近 keep 版，且 `.json` 与 `.diff.json` **成对**删（留半套会让回滚/读面各自失明）；
      2. 认不出版本号的文件（`.tmp` 半截件、别人放的东西）一律不动——误删临时件会把一次成功烘焙变半态；
      3. 版本号跨 99 之后按**数字**比较，不按字典序（`v100` 字典序排在 `v99` 前面是老坑）。
    """

    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="params-retention-")
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)

    def _seed(self, versions):
        for ver in versions:
            hr.write_params_snapshot(self.tmp, ver, {"a": 1})
            hr.write_params_diff(self.tmp, "v0-20260101", ver, "20261211", {}, {"a": 1})

    def test_keeps_newest_and_deletes_pairs(self):
        self._seed(["v1-20261201", "v2-20261202", "v3-20261203", "v4-20261204"])
        deleted, kept, freed = hr.prune_params_snapshots(self.tmp, keep=2)
        self.assertEqual(kept, 2)
        self.assertEqual(deleted, 4)  # 两个旧版本 × (快照 + diff)
        self.assertGreater(freed, 0)
        left = sorted(os.listdir(os.path.join(self.tmp, ".params")))
        self.assertEqual(left, ["v3-20261203.diff.json", "v3-20261203.json",
                                "v4-20261204.diff.json", "v4-20261204.json"])

    def test_unknown_files_untouched(self):
        self._seed(["v1-20261201", "v2-20261202", "v3-20261203"])
        junk = os.path.join(self.tmp, ".params", "v2-20261202.json.tmp")
        _write_json(junk, {"half": "written"})
        other = os.path.join(self.tmp, ".params", "notes.txt")
        _write_json(other, {"note": 1})
        hr.prune_params_snapshots(self.tmp, keep=1)
        self.assertTrue(os.path.exists(junk), "半截临时件被删了（可能正在被写）")
        self.assertTrue(os.path.exists(other), "非快照文件被删了")

    def test_numeric_not_lexical_order(self):
        # v99 与 v100 必须按数字比：字典序会把 v100 当成更旧的那个删掉。
        self._seed(["v99-20261201", "v100-20261201"])
        hr.prune_params_snapshots(self.tmp, keep=1)
        left = sorted(os.listdir(os.path.join(self.tmp, ".params")))
        self.assertEqual(left, ["v100-20261201.diff.json", "v100-20261201.json"])

    def test_under_keep_is_noop(self):
        self._seed(["v1-20261201", "v2-20261202"])
        deleted, kept, freed = hr.prune_params_snapshots(self.tmp, keep=12)
        self.assertEqual((deleted, kept, freed), (0, 2, 0))


class TestRollback(unittest.TestCase):
    """M3/M4：回滚预览零写盘、apply 只覆盖运行态、缺快照拒绝。"""

    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="rollback-")
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)
        self.old_cwd = os.getcwd()
        os.chdir(self.tmp)
        self.addCleanup(os.chdir, self.old_cwd)
        self.old_out = os.environ.get("CARRIER_OUT_DIR")
        os.environ["CARRIER_OUT_DIR"] = self.tmp
        self.addCleanup(self._restore_env)
        self.params_path = os.path.join("qmt_gateway", "local_executor_params.json")

    def _restore_env(self):
        if self.old_out is None:
            os.environ.pop("CARRIER_OUT_DIR", None)
        else:
            os.environ["CARRIER_OUT_DIR"] = self.old_out

    def _seed(self, cur_params, cur_ver="v8-20261211"):
        _write_json(self.params_path,
                    {"strategy_version": cur_ver, "params": dict(cur_params)})
        # 仓库静态基座：回滚**绝不许**碰它（负锁在 apply 用例里断言）。
        _write_json(os.path.join("qmt_gateway", "local_executor_params.base.json"),
                    {"strategy_version": "v1-20261101", "params": {"stale_order_sec": 600}})

    def test_preview_writes_zero_bytes(self):
        self._seed({"a": 1, "b": 2})
        hr.write_params_snapshot(self.tmp, "v5-20261211", {"a": 1, "b": 99})
        before = open(self.params_path, "rb").read()
        rc = hr.rollback_to_version("v5-20261211", apply=False)
        after = open(self.params_path, "rb").read()
        self.assertEqual(rc, 0)
        # 预览是只读：运行态文件逐字节不变。
        self.assertEqual(before, after)

    def test_missing_snapshot_rejected(self):
        self._seed({"a": 1})
        rc = hr.rollback_to_version("v404-20261211", apply=False)
        self.assertEqual(rc, 2)

    def test_empty_snapshot_rejected(self):
        self._seed({"a": 1})
        hr.write_params_snapshot(self.tmp, "v5-20261211", {})
        rc = hr.rollback_to_version("v5-20261211", apply=False)
        self.assertEqual(rc, 2)

    def test_apply_overwrites_runtime_only(self):
        self._seed({"a": 1, "b": 2}, cur_ver="v8-20261211")
        hr.write_params_snapshot(self.tmp, "v5-20261211", {"a": 1, "b": 99, "c": 3})
        base_path = os.path.join("qmt_gateway", "local_executor_params.base.json")
        base_before = open(base_path, "rb").read()
        rc = hr.rollback_to_version("v5-20261211", apply=True)
        # 成功 apply 返回 None（调用方继续走正常 replay 烘焙）。
        self.assertIsNone(rc)
        doc = _read_json(self.params_path)
        self.assertEqual(doc["params"], {"a": 1, "b": 99, "c": 3})
        # 版本号原地保留，不能复活历史号（单调 bump 由主流程负责）。
        self.assertEqual(doc["strategy_version"], "v8-20261211")
        # 静态基座一个字节都不许动。
        self.assertEqual(base_before, open(base_path, "rb").read())
        # 回滚本身也要落一份 diff（审计链不断），from=当前、to=回滚目标。
        diff_path = hr._params_diff_path(self.tmp, "v5-20261211")
        self.assertTrue(os.path.exists(diff_path))
        audit = _read_json(diff_path)
        self.assertEqual(audit["from_version"], "v8-20261211")
        self.assertEqual(audit["to_version"], "v5-20261211")


if __name__ == "__main__":
    unittest.main()
