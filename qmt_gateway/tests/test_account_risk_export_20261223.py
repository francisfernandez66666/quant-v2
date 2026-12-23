# -*- coding: utf-8 -*-
"""MARKET-SCALE-ACCOUNT-CAP 2026-12-23: 账号级 account_risk 导出与盒端注入锁。

中文：覆盖
  1. bake_account_risk(day) 逐账号调用导出器，账号不符 / 跨日 / 过期 / 坏 JSON /
     非白名单字段 / 超 4 KiB / ok=false 一律拒绝并留痕，不写旧值、不读别的账号；
  2. admin 失败不影响 facai（逐账号隔离）；account_risk 不进共享层；
  3. 盒端 `_sizing_view` 只注入白名单合法键，缺键一律弃权、绝不填 0。

English: behaviour locks for the per-account account_risk exporter and box-side injection.
"""
import importlib.util
import json
import os
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
GW_DIR = os.path.dirname(HERE)
REPO = os.path.dirname(GW_DIR)
SCRIPTS = os.path.join(REPO, "scripts")
BUILDER = os.path.join(SCRIPTS, "build_local_executor.py")

sys.path.insert(0, GW_DIR)
import rules_sizing  # noqa: E402


def _load(name, file):
    spec = importlib.util.spec_from_file_location(name, file)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _today():
    return datetime.now(timezone(timedelta(hours=8))).strftime("%Y%m%d")


def _day_iso(day):
    return "%s-%s-%s" % (day[:4], day[4:6], day[6:8])


def _valid_doc(uid, day):
    iso = _day_iso(day)
    return {
        "schema_version": 1, "user_id": uid, "day": iso,
        "generated_at": iso + "T10:00:00+08:00",
        "asof": iso + "T10:00:00+08:00", "asof_age_sec": 30.0,
        "equity": 100000.0, "equity_drawdown": 0.20,
        "window_stop_losses": 0, "stop_loss_offset_pct": 3.0,
        "base_stop_loss_pct": 6.0, "ok": True, "reason": "",
    }


class _ExportHarness(object):
    """Write a fake exporter executable that copies a fixture file to --out."""

    def __init__(self):
        self.dir = tempfile.mkdtemp()
        self.fixture = os.path.join(self.dir, "fixture.json")
        self.script = os.path.join(self.dir, "fake_export.py")
        with open(self.script, "w", encoding="utf-8") as fh:
            fh.write(
                "#!/usr/bin/env python3\n"
                "import os, shutil, sys\n"
                "args = sys.argv[1:]\n"
                "out = args[args.index('--out') + 1]\n"
                "shutil.copyfile(os.environ['RISK_TEST_DOC'], out)\n")
        os.chmod(self.script, 0o755)

    def set_doc(self, doc):
        if isinstance(doc, (bytes, str)):
            data = doc if isinstance(doc, bytes) else doc.encode("utf-8")
            with open(self.fixture, "wb") as fh:
                fh.write(data)
        else:
            with open(self.fixture, "w", encoding="utf-8") as fh:
                json.dump(doc, fh)


# 炉端账户风险烘焙测试：白名单/日期/新鲜度/跨账号/畸形文档一律按契约处理。
class BakeAccountRiskTest(unittest.TestCase):
    def setUp(self):
        self.hr = _load("hr_account_risk_test", os.path.join(SCRIPTS, "carrier_hot_reload_gz.py"))
        self.h = _ExportHarness()
        self.today = _today()
        d = tempfile.mkdtemp()
        build = os.path.join(d, "build")
        os.makedirs(os.path.join(build, "qmt_gateway"))
        self.hr.BUILD_DIR = build
        self.hr.LIVE_DB = os.path.join(d, "live.db")
        self.hr.ACCOUNT_UID = "u_admin"
        with open(os.path.join(build, "qmt_gateway", "local_executor_params.json"),
                  "w", encoding="utf-8") as fh:
            json.dump({"params": {"t_regime_stale_sec": 900.0}}, fh)
        self.env = mock.patch.dict(os.environ, {
            "EXPORT_ACCOUNT_RISK_BIN": self.h.script,
            "RISK_TEST_DOC": self.h.fixture,
        })
        self.env.start()
        self.h.set_doc(_valid_doc("u_admin", self.today))

    def tearDown(self):
        self.env.stop()

    def _bake(self, uid="u_admin", day=None):
        self.hr.ACCOUNT_UID = uid
        return self.hr.bake_account_risk(day or self.today)

    def test_valid_doc_is_baked(self):
        doc = self._bake()
        self.assertEqual(doc["user_id"], "u_admin")
        self.assertEqual(doc["equity_drawdown"], 0.20)
        # 临时文件已清理
        out_dir = os.path.join(self.hr.BUILD_DIR, "qmt_gateway")
        self.assertEqual([f for f in os.listdir(out_dir) if f.endswith(".tmp.json")], [])

    def test_uid_mismatch_is_rejected(self):
        self.h.set_doc(_valid_doc("u_facai", self.today))
        self.assertEqual(self._bake(uid="u_admin"), {})

    def test_cross_day_doc_is_stale(self):
        yday = (datetime.now(timezone(timedelta(hours=8))) - timedelta(days=1)).strftime("%Y%m%d")
        self.h.set_doc(_valid_doc("u_admin", yday))
        self.assertEqual(self._bake(), {})

    def test_day_arg_not_today_is_stale_before_exec(self):
        yday = (datetime.now(timezone(timedelta(hours=8))) - timedelta(days=1)).strftime("%Y%m%d")
        self.assertEqual(self._bake(day=yday), {})

    def test_expired_age_is_stale(self):
        doc = _valid_doc("u_admin", self.today)
        doc["asof_age_sec"] = 901.0
        self.h.set_doc(doc)
        self.assertEqual(self._bake(), {})

    def test_bad_json_is_rejected(self):
        self.h.set_doc("{not-json")
        self.assertEqual(self._bake(), {})

    def test_non_whitelist_field_is_rejected(self):
        doc = _valid_doc("u_admin", self.today)
        doc["secret_token"] = "x"
        self.h.set_doc(doc)
        self.assertEqual(self._bake(), {})

    def test_oversize_doc_is_rejected(self):
        doc = _valid_doc("u_admin", self.today)
        doc["reason"] = "x" * 5000
        self.h.set_doc(doc)
        self.assertEqual(self._bake(), {})

    def test_ok_false_is_rejected(self):
        doc = _valid_doc("u_admin", self.today)
        doc["ok"] = False
        self.h.set_doc(doc)
        self.assertEqual(self._bake(), {})

    def test_non_finite_numeric_is_rejected(self):
        doc = _valid_doc("u_admin", self.today)
        self.h.set_doc(json.dumps(doc).replace("0.2", "NaN", 1))
        self.assertEqual(self._bake(), {})

    def test_missing_required_field_is_rejected(self):
        doc = _valid_doc("u_admin", self.today)
        doc.pop("asof_age_sec")
        self.h.set_doc(doc)
        self.assertEqual(self._bake(), {})

    def test_admin_failure_does_not_affect_facai(self):
        # admin 拿到错的（facai 的）文档 -> 拒绝
        self.h.set_doc(_valid_doc("u_facai", self.today))
        self.assertEqual(self._bake(uid="u_admin"), {})
        # facai 自己的有效文档照常通过，互不影响
        self.h.set_doc(_valid_doc("u_facai", self.today))
        self.assertEqual(self._bake(uid="u_facai")["user_id"], "u_facai")

    def test_account_risk_never_in_shared_layer(self):
        self.assertNotIn("account_risk", self.hr.SHARED_RUNTIME_KEYS)
        self.assertNotIn("account_risk", self.hr.T_MACRO_MARKET_FIELDS)
        self.assertIn("account_risk", self.hr.ACCOUNT_RUNTIME_KEYS)
        self.assertNotIn("account_risk", self.hr.load_shared_doc.__doc__ or "")
        # 共享文档自身不含该键（固定九键 + 其它共享产物都不列它）
        self.assertNotIn("account_risk", self.hr.SHARED_RUNTIME_KEYS)


class BoxSizingViewInjectionTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        proc = subprocess.run(
            [sys.executable, BUILDER, "--target", "sandbox", "--out-dir", cls.dir],
            capture_output=True, text=True, cwd=REPO)
        path = ""
        for token in proc.stdout.replace("\n", " ").split():
            if token.startswith("artifact="):
                path = token.split("=", 1)[1]
        if proc.returncode != 0 or not path:
            raise AssertionError("sandbox build failed: " + (proc.stdout + proc.stderr)[-800:])
        cls.mod = _load("sandbox_account_risk_under_test", path)

    def setUp(self):
        self.saved = dict(self.mod.PARAMS)
        self.mod.PARAMS["account_uid"] = "u_box"

    def tearDown(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.saved)

    def _doc(self, **over):
        today = self.mod.day_key(self.mod.now_cn())
        doc = {"schema_version": 1, "user_id": "u_box", "day": today,
               "generated_at": today, "asof": today, "asof_age_sec": 30.0,
               "equity": 100000.0, "equity_drawdown": 0.2,
               "window_stop_losses": 2, "stop_loss_offset_pct": 3.0,
               "base_stop_loss_pct": 6.0, "ok": True, "reason": ""}
        doc.update(over)
        return doc

    def test_sizing_view_maps_whitelisted_fields_only(self):
        self.mod.PARAMS["account_risk"] = self._doc()
        view = self.mod._sizing_view({}, {}, [])
        for key in ("equity", "equity_drawdown", "window_stop_losses",
                    "stop_loss_offset_pct", "base_stop_loss_pct"):
            self.assertIn(key, view)
        self.assertNotIn("user_id", view)
        self.assertNotIn("ok", view)
        self.assertNotIn("reason", view)
        self.assertAlmostEqual(
            rules_sizing.account_scale(self.mod.PARAMS, view), 0.5, places=9)

    def test_missing_account_risk_never_injects_zero(self):
        self.mod.PARAMS.pop("account_risk", None)
        view = self.mod._sizing_view({}, {}, [])
        for key in ("equity", "equity_drawdown", "window_stop_losses",
                    "stop_loss_offset_pct", "base_stop_loss_pct"):
            self.assertNotIn(key, view)
        self.assertIsNone(rules_sizing.account_scale(self.mod.PARAMS, view))
        # ceiling 仍在（盒端不会比云端更激进）
        self.assertIn("market_scale_ceiling", view)


if __name__ == "__main__":
    unittest.main()
