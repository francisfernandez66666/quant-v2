# test_risk_list_daily_20261218.py — §FACAI-BOX-SIGNALS C 当日口径锁（2026-12-18/19）。
import contextlib
import datetime
import importlib.util
import io
import json
import os
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
SCRIPT = os.path.join(REPO, "scripts", "gen_carrier_risk_list.py")


def _load():
    spec = importlib.util.spec_from_file_location("risk_daily_20261218", SCRIPT)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class RiskListDailyTest(unittest.TestCase):
    # 中文：每个用例加载独立模块并把构建副本指到临时目录，避免往仓库 qmt_gateway/ 写产物。
    def setUp(self):
        self.mod = _load()
        self.mod.BUILD_SHARED_COPY = os.path.join(
            tempfile.mkdtemp(), "carrier_shared_copy.json")

    def test_cross_day_resets_and_merges_incoming(self):
        merged, changed = self.mod.merge(["000001"], ["000002"], "2026-12-17", "2026-12-18")
        self.assertEqual(merged, ["000002"])
        self.assertTrue(changed)

    def test_same_day_union_and_none_keeps_previous(self):
        merged, _ = self.mod.merge(["000001"], ["000002"], "2026-12-18", "2026-12-18")
        self.assertEqual(merged, ["000001", "000002"])
        merged2, changed2 = self.mod.merge(["000001"], None, "2026-12-18", "2026-12-18")
        self.assertEqual(merged2, ["000001"])
        self.assertFalse(changed2)

    def test_cross_day_none_clears_and_marks_day(self):
        merged, changed = self.mod.merge(["000001"], None, "2026-12-17", "2026-12-18")
        self.assertEqual(merged, [])
        self.assertTrue(changed)
        merged2, changed2 = self.mod.merge([], None, "", "2026-12-18")
        self.assertEqual(merged2, [])
        self.assertTrue(changed2)

    def test_norm_and_suffix(self):
        merged, _ = self.mod.merge([], ["000001.SZ", "600000.SH"], "2026-12-17", "2026-12-18")
        self.assertEqual(merged, ["000001", "600000"])

    # 中文：全合格账号当日 news_gate 负分并集（跨日快照跳过、auth 读失败返回 None）。
    def test_collect_incoming_unions_all_accounts_same_day(self):
        d = tempfile.mkdtemp()
        today = "20261219"
        for uid, snap in (
                ("u_a", {"day": "2026-12-19", "negative_codes": {"000001.SZ": 1},
                         "sector_negative_codes": ["600000"]}),
                ("u_b", {"day": today, "negative_codes": ["000001", "000002"]}),
                ("u_c", {"day": "2026-12-18", "negative_codes": ["000009"]})):
            acct = os.path.join(d, "accounts", uid)
            os.makedirs(acct)
            with open(os.path.join(acct, "news_gate_today.json"), "w", encoding="utf-8") as fh:
                json.dump(snap, fh)
        with mock.patch.object(self.mod, "_qualified_account_uids",
                               return_value=["u_a", "u_b", "u_c"]):
            incoming, n = self.mod.collect_incoming(today, data_dir=d)
        self.assertEqual(n, 2)
        self.assertEqual(incoming, {"000001", "000002", "600000"})
        with mock.patch.object(self.mod, "_qualified_account_uids", return_value=None):
            self.assertEqual(self.mod.collect_incoming(today, data_dir=d), (None, 0))

    # 中文：main 原子写共享产物（0600）并更新 shared_hash；--check 只读对账漂移非零。
    def test_main_writes_shared_doc_and_check_reads_drift(self):
        d = tempfile.mkdtemp()
        path = os.path.join(d, "carrier_shared.json")
        today_iso = self.mod._today_cn()
        today = today_iso.replace("-", "")
        with open(path, "w", encoding="utf-8") as fh:
            json.dump({"shared_day": today, "shared_hash": "old",
                       "params": {"risk_list_dynamic": ["000001"],
                                  "risk_list_dynamic_day": today_iso,
                                  "risk_list_static": ["000520"]}}, fh)
        buf = io.StringIO()
        with mock.patch.object(self.mod, "collect_incoming",
                               return_value=({"000002"}, 2)):
            with contextlib.redirect_stdout(buf):
                rc = self.mod.main(["--shared-doc", path])
        self.assertEqual(rc, 0)
        self.assertIn("RISKLIST_RESULT=OK written=1", buf.getvalue())
        doc = json.load(open(path, encoding="utf-8"))
        self.assertEqual(doc["params"]["risk_list_dynamic"], ["000001", "000002"])
        self.assertNotEqual(doc["shared_hash"], "old")
        # --check 已对齐 → 0；再出现新 incoming → 1（只读不写）。
        with mock.patch.object(self.mod, "collect_incoming",
                               return_value=({"000002"}, 2)):
            self.assertEqual(self.mod.main(["--check", "--shared-doc", path]), 0)
        before = open(path, encoding="utf-8").read()
        with mock.patch.object(self.mod, "collect_incoming",
                               return_value=({"000003"}, 2)):
            self.assertEqual(self.mod.main(["--check", "--shared-doc", path]), 1)
        self.assertEqual(open(path, encoding="utf-8").read(), before)

    # 中文：跨日且 incoming=None 时清空旧清单并写入当日日期（不继承昨日）。
    def test_main_cross_day_incoming_none_clears_shared(self):
        d = tempfile.mkdtemp()
        path = os.path.join(d, "carrier_shared.json")
        today_iso = self.mod._today_cn()
        today = today_iso.replace("-", "")
        with open(path, "w", encoding="utf-8") as fh:
            json.dump({"shared_day": today, "shared_hash": "old",
                       "params": {"risk_list_dynamic": ["000001"],
                                  "risk_list_dynamic_day": "2026-01-01"}}, fh)
        with mock.patch.object(self.mod, "collect_incoming", return_value=(None, 0)):
            rc = self.mod.main(["--shared-doc", path])
        self.assertEqual(rc, 0)
        doc = json.load(open(path, encoding="utf-8"))
        self.assertEqual(doc["params"]["risk_list_dynamic"], [])
        self.assertEqual(doc["params"]["risk_list_dynamic_day"], today_iso)


if __name__ == "__main__":
    unittest.main()
