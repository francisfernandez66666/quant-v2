# test_box_key_alloc_20261207.py — §HUANGTAI §3.6（2026-12-07）盒子 key 分配判据。
#
# owner 裁决 #7：盒子计算与回传**只取已分配过盒子 key 的账号**。本文件锁三件事：
#   1. 单一判据载体 `accounts/<uid>/box_key.json`：缺文件/过期/半截记录一律未分配；
#   2. 烘焙入口（main）与 SSH 兜底腿都走这条判据——不是"碰巧有 host 映射"；
#   3. 负锁：心跳/环回网关不再能替代分配记录（旧启发式回潮即红）。
import datetime
import importlib.util
import json
import os
import shutil
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
SCRIPTS = os.path.join(REPO, "scripts")
HOTRELOAD = os.path.join(SCRIPTS, "carrier_hot_reload_gz.py")


def _load_box_key():
    path = os.path.join(SCRIPTS, "carrier_box_key.py")
    spec = importlib.util.spec_from_file_location("carrier_box_key_under_test", path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _load_hotreload(data_dir, name="hr_box_key_under_test"):
    os.environ["QUANT_DATA_DIR"] = data_dir
    spec = importlib.util.spec_from_file_location(name, HOTRELOAD)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _write_key(data_dir, uid, doc=None):
    acct = os.path.join(data_dir, "accounts", uid)
    os.makedirs(acct, exist_ok=True)
    body = doc if doc is not None else {
        "uid": uid, "key_id": "k1", "allocated_at": "2026-12-07T10:00:00Z"}
    with open(os.path.join(acct, "box_key.json"), "w", encoding="utf-8") as fh:
        json.dump(body, fh)


class BoxKeyCriterionTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(prefix="boxkey_")
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        self.mod = _load_box_key()

    def test_missing_file_is_unallocated(self):
        self.assertFalse(self.mod.box_allocated("u_a", self.dir))
        self.assertEqual(self.mod.box_allocated_why("u_a", self.dir)[1], "missing")

    def test_valid_manifest_is_allocated(self):
        _write_key(self.dir, "u_a")
        self.assertTrue(self.mod.box_allocated("u_a", self.dir))

    def test_expired_manifest_is_unallocated(self):
        _write_key(self.dir, "u_a", {
            "uid": "u_a", "key_id": "k", "allocated_at": "2026-01-01T00:00:00Z",
            "expires_at": "2026-06-01T00:00:00Z"})
        self.assertFalse(self.mod.box_allocated("u_a", self.dir))
        self.assertEqual(self.mod.box_allocated_why("u_a", self.dir)[1], "expired")

    def test_half_record_is_unallocated(self):
        _write_key(self.dir, "u_a", {"uid": "u_a", "allocated_at": "2026-12-07T10:00:00Z"})
        self.assertFalse(self.mod.box_allocated("u_a", self.dir))

    def test_empty_uid_is_unallocated(self):
        self.assertFalse(self.mod.box_allocated("", self.dir))

    def test_allocate_writes_no_secret(self):
        path = self.mod.allocate("u_new", self.dir)
        with open(path, encoding="utf-8") as fh:
            doc = json.load(fh)
        self.assertTrue(doc.get("key_id"))
        self.assertNotIn("token", doc)
        self.assertTrue(self.mod.box_allocated("u_new", self.dir))


class HotreloadBoxKeyGateTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(prefix="boxkey_hr_")
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)

    def test_main_skips_account_without_box_key(self):
        mod = _load_hotreload(self.dir, "hr_nokey")
        with mock.patch("builtins.print") as out:
            rc = mod.main()
        self.assertEqual(rc, 0)
        printed = "\n".join(str(c) for c in out.call_args_list)
        self.assertIn("HOTRELOAD_GZ_NO_BOX_KEY", printed)

    def test_ssh_trigger_requires_box_key_not_host_mapping(self):
        mod = _load_hotreload(self.dir, "hr_ssh")
        # 即使显式给了 host 映射，没有分配记录也不许打盒子。
        with mock.patch.dict(os.environ, {"BOX_SSH_HOST_u_friend": "10.77.0.9"}, clear=False):
            mod.ACCOUNT_UID = "u_friend"
            ok, why = mod.ssh_intraday_trigger("v-test")
        self.assertFalse(ok)
        self.assertEqual(why, "no_box_key")


if __name__ == "__main__":
    unittest.main()
