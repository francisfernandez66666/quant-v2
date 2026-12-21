# -*- coding: utf-8 -*-
"""test_vwap_pullback_remote_20261215.py — §VWAP-PULLBACK-REMOTE / §ORDER-ATTR 行为锁（2026-12-15）。

覆盖方案 §5.1 的软回踩断言：
  * 烘焙链基座键名是载体名 vwap_pullback_*，账号覆盖键名是 Go 名 entry_pullback_*；
  * 改静态 base ⇒ 重烘产物跟着变（端到端因果，不是"文件里正好也是 0.6"）；
  * max_gap 三态归一（账号 0 ⇒ 1.0、负数 ⇒ 0、正数原值）；
  * 生效值进 payload（sha 变化）且与 doc2["params"] 同变量；
  * 盒侧 _pullback_limit_price：pct=0.6/1.0 两例、max_gap 下限、pct<=0 关闸、单位锁（0.007）；
  * 四处出厂值一致（config.go / ExecutionRiskPanel.jsx / local_executor_params.json / local_executor.py）。
"""
import contextlib
import datetime
import importlib.util
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
HOTRELOAD = os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py")
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")

_ENV_KEYS = ("CARRIER_BUILD_DIR", "QUANT_DATA_DIR", "LIVE_DB", "HOTRELOAD_STATE", "CARRIER_OUT_DIR")


def _load_hotreload(root):
    """按临时树加载一份全新 hot-reload 模块（路径常量在 import 期求值）。"""
    build = os.path.join(root, "carrier_build")
    os.makedirs(os.path.join(build, "qmt_gateway"), exist_ok=True)
    os.environ["CARRIER_BUILD_DIR"] = build
    os.environ["QUANT_DATA_DIR"] = root
    os.environ["LIVE_DB"] = os.path.join(root, "live.db")
    os.environ["HOTRELOAD_STATE"] = os.path.join(root, "state.sha")
    os.environ["CARRIER_OUT_DIR"] = os.path.join(root, "out")
    spec = importlib.util.spec_from_file_location("hotreload_vwap_%d" % id(root), HOTRELOAD)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _run_side_effect(cmd, cwd=None):
    if isinstance(cmd, (list, tuple)) and len(cmd) > 1 and cmd[1] == "scripts/build_local_executor.py":
        raise RuntimeError("bake reached")
    return mock.Mock(returncode=0, stdout="", stderr="")


def _sha(stdout):
    m = re.search(r"HOTRELOAD_GZ payload uid=\S+ sha=([0-9a-f]+)", stdout)
    return m.group(1) if m else ""


class HotReloadVwapPullbackTest(unittest.TestCase):
    """烘焙链：基座键空间 / 账号覆盖 / 三态归一 / payload 指纹。"""

    def setUp(self):
        self._env_saved = {k: os.environ.get(k) for k in _ENV_KEYS}
        self.addCleanup(self._restore_env)
        self.root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.root, ignore_errors=True)
        self.mod = _load_hotreload(self.root)
        self.build = self.mod.BUILD_DIR
        self.params_path = os.path.join(self.build, "qmt_gateway", "local_executor_params.json")
        self.base_path = os.path.join(self.build, "qmt_gateway", self.mod.PARAMS_BASE_NAME)
        self._write_params({"strategy_version": "v16-20261111", "params": {}})
        # 基座真源（载体名）：0.6 / 1.0。
        self._write_base({"params": {"vwap_pullback_pct": 0.6,
                                     "vwap_pullback_max_gap_pct": 1.0}})
        today = datetime.datetime.now(
            datetime.timezone(datetime.timedelta(hours=8))).strftime("%Y%m%d")
        with open(os.path.join(self.build, "qmt_gateway", "carrier_shared.json"),
                  "w", encoding="utf-8") as fh:
            json.dump({"shared_day": today, "shared_hash": "test",
                       "precalc_meta": {}, "sector_map_meta": {},
                       "params": {"precalc": {}, "sector_map": {},
                                  "sector_state": {}, "sector_state_map": {},
                                  "sector_state_day": today,
                                  "flow_snapshot": {},
                                  "side_policy": {"enabled": False, "day": today},
                                  "risk_list_dynamic": [],
                                  "risk_list_dynamic_day": today,
                                  "t_macro_market": {}}}, fh, ensure_ascii=True)
        self.old_cwd = os.getcwd() if os.path.isdir(".") else REPO
        os.chdir(self.build)
        self.addCleanup(os.chdir, self.old_cwd)

    def _restore_env(self):
        for k, v in self._env_saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v

    def _write_params(self, doc):
        with open(self.params_path, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=True)

    def _write_base(self, doc):
        with open(self.base_path, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=True)

    def _params(self):
        with open(self.params_path, encoding="utf-8") as fh:
            return json.load(fh).get("params") or {}

    def _qc(self, qmt=None):
        qc = {"qmt": {"strategies": ["dragon"]}, "rules": {}}
        if qmt is not None:
            qc["rules"]["qmt"] = qmt
        return qc

    def _patches(self, qc, abort):
        """装配 _main_impl 的桩集合：load_live 注入账号配置 qc；
        abort='sha' 在静态基座回写处截停（验 payload sha），否则在构建期截停（验产物 params）。"""
        patches = {
            "publish_gateway_files": mock.Mock(return_value=None),
            "load_live": mock.Mock(return_value=(qc, [{"id": "fac_1"}])),
            "extract_news_gate": mock.Mock(return_value=None),
            "extract_bearish": mock.Mock(return_value=[]),
            "extract_bullish": mock.Mock(return_value={}),
            "extract_signal_codes": mock.Mock(return_value=[]),
            "extract_buy_codes": mock.Mock(return_value=set()),
            "extract_score_rank": mock.Mock(return_value={}),
            "load_precalc": mock.Mock(return_value=({}, {})),
            "load_sector_map": mock.Mock(return_value=({}, {})),
            "bake_t_anchor_book": mock.Mock(return_value={}),
            "bake_t_macro": mock.Mock(return_value={}),
            "bake_asset_specs": mock.Mock(return_value=({}, [])),
            "bake_flow_snapshot": mock.Mock(return_value=({}, False)),
            "runtime_side_policy_enabled": mock.Mock(return_value=False),
            "reap_side_policy_requests": mock.Mock(return_value=None),
            "state_sha_read": mock.Mock(return_value=""),
            "state_sha_write": mock.Mock(return_value=None),
            "rebuild_snapshots": mock.Mock(return_value=([], [])),
            "bake_tp_plan": mock.Mock(return_value={}),
            "allocate_version": mock.Mock(return_value=("v17-20261215", None)),
            "release_version": mock.Mock(return_value=None),
            "restore_params_version": mock.Mock(return_value=None),
            "bake_sector_trend": mock.Mock(return_value=("20261215", {})),
            "_load_sector_map": mock.Mock(return_value={}),
            # §LEGACY-POSITION-TRANSITION：本文件只测 VWAP 覆盖与参数派生，
            # 老仓绑定状态机另有专项测试；这里固定返回空表避免读写生产状态文件。
            "update_legacy_bindings": mock.Mock(return_value=[]),
        }
        if abort == "sha":
            patches["apply_static_params_base"] = mock.Mock(
                side_effect=RuntimeError("sha reached"))
        else:
            patches["apply_static_params_base"] = mock.Mock(return_value=0)
            patches["run"] = mock.Mock(side_effect=_run_side_effect)
        return patches

    def _run(self, qc, abort="build"):
        patches = self._patches(qc, abort)
        buf = io.StringIO()
        with contextlib.ExitStack() as stack:
            for name, value in patches.items():
                stack.enter_context(mock.patch.object(self.mod, name, value))
            with mock.patch.object(sys, "argv", ["hotreload", "--no-pregen"]):
                with contextlib.redirect_stdout(buf):
                    with self.assertRaises(RuntimeError):
                        self.mod._main_impl()
        return buf.getvalue()

    def test_base_keys_feed_params(self):
        """基座键是载体名 vwap_pullback_*；账号没写时产物直接取 base 值。"""
        self._run(self._qc())
        p = self._params()
        self.assertEqual(p["vwap_pullback_pct"], 0.6)
        self.assertEqual(p["vwap_pullback_max_gap_pct"], 1.0)

    def test_changing_static_base_changes_baked_params(self):
        """端到端因果：改静态 base ⇒ 重烘产物跟着变（基座键名写错会红）。"""
        self._write_base({"params": {"vwap_pullback_pct": 0.85,
                                     "vwap_pullback_max_gap_pct": 0.8}})
        self._run(self._qc())
        p = self._params()
        self.assertEqual(p["vwap_pullback_pct"], 0.85)
        self.assertEqual(p["vwap_pullback_max_gap_pct"], 0.8)

    def test_account_override_and_zero_gap_normalization(self):
        """账号覆盖键是 Go 名 entry_pullback_*；max_gap=0 按 Go 语义归一为 1.0。"""
        self._run(self._qc({"entry_pullback_pct": 0.7,
                            "entry_pullback_max_gap_pct": 0}))
        p = self._params()
        self.assertEqual(p["vwap_pullback_pct"], 0.7)
        self.assertEqual(p["vwap_pullback_max_gap_pct"], 1.0)

    def test_negative_gap_override_disables_floor(self):
        """max_gap<0 ⇒ Go 语义取消下限护栏，烘成载体侧 0。"""
        self._run(self._qc({"entry_pullback_max_gap_pct": -1}))
        p = self._params()
        self.assertEqual(p["vwap_pullback_max_gap_pct"], 0.0)

    def test_top_level_qmt_shape_from_auth_json(self):
        """现网 auth.json 真形态：qmt 在顶层（无 rules 包裹）也必须被账号覆盖读到。"""
        qc = {"qmt": {"strategies": ["dragon"], "entry_pullback_pct": 0.7,
                      "entry_pullback_max_gap_pct": 0}}
        self._run(qc)
        p = self._params()
        self.assertEqual(p["vwap_pullback_pct"], 0.7)
        self.assertEqual(p["vwap_pullback_max_gap_pct"], 1.0)

    def test_override_changes_sha(self):
        """生效值必须进 payload：账号覆盖不同 ⇒ sha 必须不同（否则 NOTHING_TO_DO）。"""
        out_a = self._run(self._qc(), abort="sha")
        out_b = self._run(self._qc({"entry_pullback_pct": 0.7}), abort="sha")
        sha_a, sha_b = _sha(out_a), _sha(out_b)
        self.assertTrue(sha_a and sha_b, "sha 未打印: %r / %r" % (out_a[-200:], out_b[-200:]))
        self.assertNotEqual(sha_a, sha_b, "账号覆盖改了但烘焙 sha 不变（盒子会停在旧值）")


def _build_sandbox(out_dir):
    proc = subprocess.run(
        [sys.executable, BUILDER, "--target", "sandbox", "--out-dir", out_dir],
        capture_output=True, text=True, cwd=REPO)
    path = ""
    for token in proc.stdout.replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    return proc.returncode, proc.stdout + proc.stderr, path


def _load_module(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class PullbackPriceBehaviorTest(unittest.TestCase):
    """盒侧 _pullback_limit_price：0.6/1.0 两例、max_gap 下限、pct<=0 关闸、单位锁。"""

    @classmethod
    def setUpClass(cls):
        cls.dir = os.path.join(os.path.sep, "tmp", "quant_sandbox_vwap_20261215")
        os.makedirs(cls.dir, exist_ok=True)
        rc, out, path = _build_sandbox(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load_module(path, "sandbox_vwap_20261215")
        cls.base = dict(cls.mod.PARAMS)

    def setUp(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.base)

    def test_baked_pullback_knobs(self):
        """产物 PARAMS 必须带 0.6 / 1.0（与静态参数文件一致）。"""
        self.assertEqual(float(self.mod.PARAMS["vwap_pullback_pct"]), 0.6)
        self.assertEqual(float(self.mod.PARAMS["vwap_pullback_max_gap_pct"]), 1.0)
        self.assertIs(self.mod.PARAMS["signal_price_exact_enabled"], True)

    def test_pct_06_and_10_targets(self):
        self.mod.PARAMS["vwap_pullback_max_gap_pct"] = 0.0
        self.mod.PARAMS["vwap_pullback_pct"] = 0.6
        self.assertEqual(self.mod._pullback_limit_price(10.0, 10.0, 11.0, 9.0), 9.94)
        self.mod.PARAMS["vwap_pullback_pct"] = 1.0
        self.assertEqual(self.mod._pullback_limit_price(10.0, 10.0, 11.0, 9.0), 9.90)

    def test_max_gap_floor_lifts_target(self):
        """VWAP 远低于现价时，让价下限把目标抬到 last×(1-gap%)。"""
        self.mod.PARAMS["vwap_pullback_pct"] = 0.6
        self.mod.PARAMS["vwap_pullback_max_gap_pct"] = 1.0
        # vwap=10 → target=9.94；last=12 → 下限 12×0.99=11.88 ⇒ 取 11.88
        self.assertEqual(self.mod._pullback_limit_price(10.0, 12.0, 13.0, 9.0), 11.88)

    def test_pct_zero_disables_pullback(self):
        self.mod.PARAMS["vwap_pullback_pct"] = 0.0
        self.assertIsNone(self.mod._pullback_limit_price(10.0, 10.0, 11.0, 9.0))
        self.mod.PARAMS["vwap_pullback_pct"] = -0.5
        self.assertIsNone(self.mod._pullback_limit_price(10.0, 10.0, 11.0, 9.0))

    def test_unit_lock_0007_is_not_07_percent(self):
        """0.007 是 0.007%，不是 0.7%：vwap=100 ⇒ 99.993 取整 99.99，不是 99.30。"""
        self.mod.PARAMS["vwap_pullback_max_gap_pct"] = 0.0
        self.mod.PARAMS["vwap_pullback_pct"] = 0.007
        got = self.mod._pullback_limit_price(100.0, 100.0, 110.0, 90.0)
        self.assertEqual(got, 99.99)
        self.assertNotEqual(got, 99.30)


class DefaultValuesAlignedTest(unittest.TestCase):
    """§340 ③ 取值一致锁：四处出厂值都是 0.6（静态检查，不依赖构建）。"""

    def test_four_places_are_06(self):
        cfg_dir = os.path.join(REPO, "internal/config")
        go = ""
        for name in sorted(os.listdir(cfg_dir)):
            if name.startswith("config") and name.endswith(".go"):
                with open(os.path.join(cfg_dir, name), encoding="utf-8") as fh:
                    go += fh.read() + "\n"
        self.assertRegex(go, r"EntryPullbackPct:\s+0\.6,")
        with open(os.path.join(REPO, "web/src/components/ExecutionRiskPanel.jsx"), encoding="utf-8") as fh:
            jsx = fh.read()
        self.assertIn("num(cfg.entry_pullback_pct, 0.6)", jsx)
        self.assertIn("num(v, 0.6)", jsx)
        with open(os.path.join(REPO, "qmt_gateway/local_executor_params.json"), encoding="utf-8") as fh:
            params = json.load(fh).get("params") or {}
        self.assertEqual(float(params["vwap_pullback_pct"]), 0.6)
        self.assertEqual(float(params["vwap_pullback_max_gap_pct"]), 1.0)
        self.assertIs(params["signal_price_exact_enabled"], True)
        with open(os.path.join(REPO, "qmt_gateway/local_executor.py"), encoding="utf-8") as fh:
            ex = fh.read()
        self.assertIn("'vwap_pullback_pct': 0.6", ex)
        self.assertIn("'vwap_pullback_max_gap_pct': 1.0", ex)
        self.assertIn("'signal_price_exact_enabled': True", ex)


if __name__ == "__main__":
    unittest.main()
