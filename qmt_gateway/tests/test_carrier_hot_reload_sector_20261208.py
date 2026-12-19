# test_carrier_hot_reload_sector_20261208.py — §SECTOR-FACTOR 烘参链行为锁（2026-12-08）。
#
# 为什么要有这份文件：板块四象限进的是**信号强度层**（`rules_sizing` 第 7 个因子），
# 而它唯一的真源是云端烘焙写进 `params.sector_state` 的那张 `{板块: state}` 表。
# 这一层错了不会报错，只会让盒子拿错象限天天打分：
#   * 连续读数（rps20/crowd/breadth）一旦进了载体，就给了"拿它二次打分"的诱因，
#     而那正是方案 §3.5 要避免的双重计数；
#   * 库补的象限若没有年龄闸，夜间链停摆后盒子会拿几周前的状态天天打分，读面上完全正常；
#   * 账号级开关的回退源若写成运行态文件（`_bp`），账号删键后会**粘住上一轮的生效值**；
#   * 象限整表或开关不纳入烘焙 sha，`NOTHING_TO_DO` 会把盒子永远停在旧值。
# 本文件按方案 §9.3 逐条锁住这七件事，全部在临时构建树里跑真 `_main_impl` 到写参段
# （外部依赖全部打桩，构建器在写参之后抛错短路），断言读的是**落盘后的 params 文件**。
#
# English: behaviour locks for the quadrant bake chain — only discrete states are baked,
# empty trend pops the key, a state change moves the bake sha, DB-carried quadrants past
# the age gate are dropped (fresh precalc still wins), and the account override falls back
# to the shipped static base (never the runtime file).
import contextlib
import datetime
import importlib.util
import io
import json
import os
import re
import shutil
import sys
import tempfile
import unittest
from unittest import mock

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
HOTRELOAD = os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py")

QUADRANT_STATES = {"offense", "overheat", "latent", "retreat"}

# 本文件要靠环境变量把模块的路径常量指到临时树，但**改完必须还原**：
# `HOTRELOAD_STATE` 等键是其他测试（`test_carrier_multitenant_20261202.py`）判"账号隔离"的输入，
# 漏还原会让后面的用例读到本轮的临时路径而假红（2026-12-09 全量 pytest 实测踩到 2 例）。
# English: env keys are restored in tearDown — leaks poisoned later cases' state-read assertions.
_ENV_KEYS = ("CARRIER_BUILD_DIR", "QUANT_DATA_DIR", "LIVE_DB", "HOTRELOAD_STATE", "CARRIER_OUT_DIR")


def _load(root):
    """Import a FRESH hot-reload module with all paths pointed at `root`.

    A fresh module per test matters: the script reads `BUILD_DIR` / `DATA_DIR` /
    `LIVE_DB` at import time to derive path constants (state sha, side-policy req,
    tp intraday state ...), and a shared module would keep the first test's tree.
    """
    build = os.path.join(root, "carrier_build")
    os.makedirs(os.path.join(build, "qmt_gateway"), exist_ok=True)
    os.environ["CARRIER_BUILD_DIR"] = build
    os.environ["QUANT_DATA_DIR"] = root
    os.environ["LIVE_DB"] = os.path.join(root, "live.db")
    os.environ["HOTRELOAD_STATE"] = os.path.join(root, "state.sha")
    os.environ["CARRIER_OUT_DIR"] = os.path.join(root, "out")
    spec = importlib.util.spec_from_file_location("hotreload_sector_%d" % id(root), HOTRELOAD)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _run_side_effect(cmd, cwd=None):
    """Stand-in for `run()`: succeed for every sync step, blow up at the builder.

    The builder call happens **after** `json.dump(doc2, ...)` (the params write we
    want to assert), so raising there leaves a fully written params file on disk
    without ever invoking the real 10-gate build.
    """
    if isinstance(cmd, (list, tuple)) and len(cmd) > 1 and cmd[1] == "scripts/build_local_executor.py":
        raise RuntimeError("bake reached")
    return mock.Mock(returncode=0, stdout="", stderr="")


def _sha(stdout):
    m = re.search(r"HOTRELOAD_GZ payload uid=\S+ sha=([0-9a-f]+)", stdout)
    return m.group(1) if m else ""


class HotReloadSectorBakeTest(unittest.TestCase):
    def setUp(self):
        # 先拍环境快照，再让 `_load` 改；还原必须排在 rmtree 之前（LIFO ⇒ 先注册先最后执行）。
        # English: snapshot env first; restore runs after the temp tree is removed (LIFO).
        self._env_saved = {k: os.environ.get(k) for k in _ENV_KEYS}
        self.addCleanup(self._restore_env)
        self.root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.root, ignore_errors=True)
        self.mod = _load(self.root)
        self.build = self.mod.BUILD_DIR
        self.params_path = os.path.join(self.build, "qmt_gateway", "local_executor_params.json")
        self.base_path = os.path.join(self.build, "qmt_gateway", self.mod.PARAMS_BASE_NAME)
        self._write_params({"strategy_version": "v16-20261111", "params": {}})
        # 静态 base 是账号级覆盖的**回退源**：出厂开（owner 2026-12-09）、幅度 0.30，
        # 与 Go 侧出厂同值。保持"打开 + 0.30"这一形态，账号覆盖必须能改它。
        self._write_base({"params": {"sector_factor_enabled": True,
                                     "sector_factor_amp": 0.30}})
        self.old_cwd = os.getcwd() if os.path.isdir(".") else REPO
        os.chdir(self.build)
        self.addCleanup(os.chdir, self.old_cwd)

    # ---- 夹具 ----
    def _restore_env(self):
        """把 `_load` 改过的环境键还原（原本不存在的键要删掉，不能留空串）。"""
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

    def _qc(self, sizing=None):
        qc = {"qmt": {"strategies": ["dragon"]}, "rules": {}}
        if sizing is not None:
            qc["rules"]["sizing"] = sizing
        return qc

    def _patches(self, qc, trend, day, abort, state_map=None):
        """All external legs of `_main_impl` are stubbed; only the sector write is real."""
        # 只把象限那一腿留成真实现，其余外部腿全部打桩——测试盯的是
        # `bake_sector_trend` → `params.sector_state` 这一段，别把别的腿的副作用带进来。
        patches = {
            "publish_gateway_files": mock.Mock(return_value=None),
            "load_live": mock.Mock(return_value=(qc, [{"id": "fac_1"}])),
            "extract_news_gate": mock.Mock(return_value=None),
            "extract_bearish": mock.Mock(return_value=[]),
            "extract_bullish": mock.Mock(return_value={}),
            "extract_signal_codes": mock.Mock(return_value=[]),
            "extract_buy_codes": mock.Mock(return_value=set()),
            "extract_score_rank": mock.Mock(return_value={}),
            # precalc 与 sector_map 都留空：本文件只测「库补那一份」与「静态 base 回退」，
            # 现算主源在别的用例里测（§9.3 #5 的两个子情形之一）。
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
            "allocate_version": mock.Mock(return_value=("v17-20261208", None)),
            "release_version": mock.Mock(return_value=None),
            "restore_params_version": mock.Mock(return_value=None),
            "bake_sector_trend": mock.Mock(return_value=(day, trend)),
            # §GAP-B-20261209：连接键的库里读取口（与 `load_sector_map` 是两个函数）。
            "_load_sector_map": mock.Mock(return_value=dict(state_map or {})),
            # §LEGACY-POSITION-TRANSITION：老仓绑定状态机由专项用例覆盖，
            # 本文件只验证板块象限烘焙，固定返回空表不触碰生产状态文件。
            "update_legacy_bindings": mock.Mock(return_value=[]),
        }
        if abort == "sha":
            # 在 sha 打印之后、静态 base 合并之前短路：只验证指纹，不写参。
            patches["apply_static_params_base"] = mock.Mock(
                side_effect=RuntimeError("sha reached"))
        else:
            patches["apply_static_params_base"] = mock.Mock(return_value=0)
            patches["run"] = mock.Mock(side_effect=_run_side_effect)
        return patches

    def _shared_today(self):
        return datetime.datetime.now(
            datetime.timezone(datetime.timedelta(hours=8))).strftime("%Y%m%d")

    # 中文：写当日共享产物 carrier_shared.json（含 sector_state / sector_state_map）。
    def _write_shared(self, trend, day, state_map=None):
        states = {}
        for name, item in (trend or {}).items():
            st = (item or {}).get("state") if isinstance(item, dict) else item
            if st:
                states[name] = str(st)
        today = self._shared_today()
        shared = {
            "shared_day": today, "shared_hash": "test",
            "precalc_meta": {}, "sector_map_meta": {},
            "params": {
                "precalc": {}, "sector_map": {},
                "sector_state": states,
                "sector_state_map": dict(state_map or {}),
                "sector_state_day": day,
                "flow_snapshot": {},
                "side_policy": {"enabled": False, "day": today},
                "risk_list_dynamic": [],
                "risk_list_dynamic_day": today,
                "t_macro_market": {},
            },
        }
        with open(os.path.join(self.build, "qmt_gateway", "carrier_shared.json"),
                  "w", encoding="utf-8") as fh:
            json.dump(shared, fh, ensure_ascii=True)

    def _run(self, qc, trend, day="20261209", abort="build", state_map=None):
        self._write_shared(trend, day, state_map=state_map)
        patches = self._patches(qc, trend, day, abort, state_map=state_map)
        buf = io.StringIO()
        with contextlib.ExitStack() as stack:
            for name, value in patches.items():
                stack.enter_context(mock.patch.object(self.mod, name, value))
            with mock.patch.object(sys, "argv", ["hotreload", "--no-pregen"]):
                with contextlib.redirect_stdout(buf):
                    with self.assertRaises(RuntimeError):
                        self.mod._main_impl()
        return buf.getvalue()

    # ---- §9.3 ① ----
    def test_sector_state_written_discrete_only(self):
        trend = {"A": {"state": "offense", "rps20": 80.0},
                 "B": {"state": "overheat", "crowd_pct": 90.0},
                 "C": {"state": "latent"},
                 "D": {"state": "retreat"}}
        self._run(self._qc(), trend)
        params = self._params()
        self.assertEqual(params["sector_state"],
                         {"A": "offense", "B": "overheat", "C": "latent", "D": "retreat"})
        self.assertTrue(set(params["sector_state"].values()) <= QUADRANT_STATES)
        self.assertEqual(params["sector_state_day"], "20261209")

    # ---- §GAP-B-20261209：连接键与 `sector_state` 同源 ----
    def test_sector_state_map_baked_from_live_db(self):
        """csrc 回落态：sector_state 的键是证监会门类名，连接键也必须同源。

        缺口 B（方案 §14.7）：`sector_map` 是东财名，`sector_state` 的键却是 csrc 名，
        两侧不同源时 `_sector_of` 查不到、第 7 因子对买入侧全票弃权且读面安静。
        """
        trend = {"C15酒、饮料和精制茶制造业": {"state": "offense"}}
        state_map = {"000995.SZ": "C15酒、饮料和精制茶制造业",
                     "600580.SH": "C15酒、饮料和精制茶制造业"}
        out = self._run(self._qc(), trend, state_map=state_map)
        params = self._params()
        self.assertEqual(params["sector_state"], {"C15酒、饮料和精制茶制造业": "offense"})
        self.assertEqual(params["sector_state_map"], state_map)
        # 读数要能回答"缺口 B 接通了吗"：2 只票落在一个真有象限的板块上。
        self.assertIn("HOTRELOAD_SECTOR_MAP_JOIN mapped=2 boards=1 hit=2", out)

    def test_sector_state_map_pops_without_states(self):
        """没有象限表时连接键一并丢弃：留着只会让人以为"应该能打分"。"""
        self._write_params({"strategy_version": "v16-20261111",
                            "params": {"sector_state_map": {"OLD": "C15"}}})
        self._run(self._qc(), {}, state_map={"000995.SZ": "C15"})
        self.assertNotIn("sector_state_map", self._params())

    def test_sector_state_map_change_moves_bake_sha(self):
        """只改归属、不改 state，也必须换指纹（否则盒子继续拿旧连接键）。"""
        trend = {"A": {"state": "offense"}}
        out1 = self._run(self._qc(), trend, abort="sha",
                         state_map={"000995.SZ": "A"})
        out2 = self._run(self._qc(), trend, abort="sha",
                         state_map={"000995.SZ": "B"})
        self.assertTrue(_sha(out1))
        self.assertNotEqual(_sha(out1), _sha(out2))

    # ---- §9.3 ② ----
    def test_empty_trend_pops_key(self):
        self._write_params({"strategy_version": "v16-20261111",
                            "params": {"sector_state": {"OLD": "offense"},
                                       "sector_state_day": "20261201"}})
        self._run(self._qc(), {})
        params = self._params()
        self.assertNotIn("sector_state", params)
        self.assertNotIn("sector_state_day", params)

    # ---- §9.3 ③ ----
    def test_state_change_moves_bake_sha(self):
        qc = self._qc()
        out1 = self._run(qc, {"A": {"state": "offense"}}, abort="sha")
        out2 = self._run(qc, {"A": {"state": "retreat"}}, abort="sha")
        self.assertTrue(_sha(out1))
        self.assertNotEqual(_sha(out1), _sha(out2))

    # ---- §9.3 ④ ----
    def test_no_continuous_readings_baked(self):
        trend = {"A": {"state": "offense", "rps20": 88.0, "crowd_pct": 92.0,
                       "breadth": 0.7, "mom5": 0.03}}
        self._run(self._qc(), trend)
        state = self._params()["sector_state"]
        self.assertEqual(state, {"A": "offense"})
        for forbidden in ("rps20", "crowd_pct", "breadth", "mom5"):
            self.assertNotIn(forbidden, state)

    # ---- §9.3 ⑤（两个子情形：precalc 在 / precalc 缺）----
    def _bake(self, fresh, carried, stale_day):
        with mock.patch.object(self.mod, "load_precalc", return_value=({}, {"x": 1})), \
             mock.patch.object(self.mod, "_load_sector_map", return_value={}), \
             mock.patch.object(self.mod, "_sector_trend_of", return_value=fresh), \
             mock.patch.object(self.mod, "_load_sector_trend_from_db",
                               return_value=(stale_day, carried)), \
             mock.patch.object(self.mod, "_write_sector_obs", return_value=0):
            buf = io.StringIO()
            with contextlib.redirect_stdout(buf):
                day, trend = self.mod.bake_sector_trend(None)
        return day, trend, buf.getvalue()

    def test_stale_db_carry_dropped_keeps_fresh(self):
        today = datetime.datetime.now().astimezone().strftime("%Y%m%d")
        stale = (datetime.datetime.strptime(today, "%Y%m%d")
                 - datetime.timedelta(days=10)).strftime("%Y%m%d")
        # 子情形 1：precalc 在 → 现算为主源，库补过期整份丢弃，现算仍非空。
        _day, trend, out = self._bake({"A": {"state": "offense"}},
                                      {"B": {"state": "offense"}}, stale)
        self.assertEqual(trend, {"A": {"state": "offense"}})
        self.assertIn("HOTRELOAD_SECTOR_STATE_STALE", out)
        # 子情形 2：precalc 也缺 → 库补同样丢弃，结果是空表（上层据此 pop，绝不整表留宿）。
        _day2, trend2, out2 = self._bake({}, {"B": {"state": "offense"}}, stale)
        self.assertEqual(trend2, {})
        self.assertIn("HOTRELOAD_SECTOR_STATE_STALE", out2)

    # ---- §9.3 ⑥ ----
    def test_account_override_and_sha(self):
        qc_on = self._qc(sizing={"sector_factor_enabled": True, "sector_factor_amp": 0.42})
        self._run(qc_on, {"A": {"state": "offense"}})
        params = self._params()
        self.assertIs(params["sector_factor_enabled"], True)
        self.assertEqual(params["sector_factor_amp"], 0.42)
        # 账号没写该键 → 保留静态 base 的出厂值（出厂开，不是被抹成 None/0）。
        qc_default = self._qc()
        self._run(qc_default, {"A": {"state": "offense"}})
        params = self._params()
        self.assertIs(params["sector_factor_enabled"], True)
        self.assertEqual(params["sector_factor_amp"], 0.30)
        # 显式 false 是账号级退路：出厂开之后仍必须能关掉。
        qc_off = self._qc(sizing={"sector_factor_enabled": False})
        self._run(qc_off, {"A": {"state": "offense"}})
        self.assertIs(self._params()["sector_factor_enabled"], False)
        # 覆盖后进 sha：开关 True vs False 必须改变烘焙指纹（幅度同为 0.30，只差开关）。
        s_on = _sha(self._run(qc_default, {"A": {"state": "offense"}}, abort="sha"))
        s_off = _sha(self._run(qc_off, {"A": {"state": "offense"}}, abort="sha"))
        self.assertTrue(s_on and s_off)
        self.assertNotEqual(s_on, s_off)

    # ---- §9.3 ⑦ ----
    def test_fallback_is_static_base_not_runtime(self):
        qc_on = self._qc(sizing={"sector_factor_enabled": True, "sector_factor_amp": 0.45})
        self._run(qc_on, {"A": {"state": "offense"}})
        self.assertIs(self._params()["sector_factor_enabled"], True)
        self.assertEqual(self._params()["sector_factor_amp"], 0.45)
        # 运行态文件此刻已带 True/0.45；把账号键清空再烘，回退源必须是静态 base。
        # 用 `_bp`（运行态）当回退源的写法在这里会粘住 True/0.45 ⇒ 必红。
        self._run(self._qc(), {"A": {"state": "offense"}})
        params = self._params()
        self.assertIs(params["sector_factor_enabled"], True)
        self.assertEqual(params["sector_factor_amp"], 0.30)


if __name__ == "__main__":
    unittest.main()
