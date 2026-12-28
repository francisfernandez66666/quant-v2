# test_precalc_shared_20261218.py — §FACAI-BOX-SIGNALS 共享 pregen/共享烘焙（2026-12-18）。
import importlib.util
import json
import os
import sqlite3
import tempfile
import unittest
from unittest import mock
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
SCRIPTS = os.path.join(REPO, "scripts")


def _load(name, file):
    spec = importlib.util.spec_from_file_location(name, file)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class PrecalcSharedTest(unittest.TestCase):
    def setUp(self):
        self.pre = _load("pregen_shared_t", os.path.join(SCRIPTS, "pregen_carrier_factors_gz.py"))
        self.hr = _load("hr_shared_t", os.path.join(SCRIPTS, "carrier_hot_reload_gz.py"))
        self.fan = _load("fanout_shared_t", os.path.join(SCRIPTS, "carrier_bake_fanout_gz.py"))

    def test_load_precalc_yesterday_returns_none(self):
        d = tempfile.mkdtemp()
        os.makedirs(os.path.join(d, "qmt_gateway"))
        yday = (datetime.now(timezone(timedelta(hours=8))) - timedelta(days=1)).strftime("%Y%m%d")
        with open(os.path.join(d, "qmt_gateway", "local_executor_precalc.json"), "w") as fh:
            json.dump({"day": yday, "precalc": {"600000.SH": {"a": 1}}}, fh)
        cwd = os.getcwd()
        try:
            os.chdir(d)
            meta, data = self.hr.load_precalc()
            self.assertEqual(meta.get("day"), yday)
            self.assertIsNone(data)
        finally:
            os.chdir(cwd)

    def test_union_symbols_and_max_codes_keeps_holdings(self):
        d = tempfile.mkdtemp()
        self.pre.DATA_DIR = d
        self.pre.MAX_CODES = 2
        for uid, syms in (("u_a", ["C", "A"]), ("u_b", ["B", "C"])):
            acct = os.path.join(d, "accounts", uid)
            os.makedirs(acct)
            with open(os.path.join(acct, "carrier_params_runtime.json"), "w") as fh:
                json.dump({"params": {"symbols": syms}}, fh)
        syms = self.pre._union_symbols({"symbols": ["D"]}, ["u_a", "u_b"])
        self.assertEqual(syms, ["A", "B"])  # sorted then MAX_CODES
        # 持仓 union 单独取，不被 MAX_CODES 截断
        db = os.path.join(d, "live.db")
        conn = sqlite3.connect(db)
        conn.execute("CREATE TABLE real_positions (ts_code TEXT, qty REAL, user_id TEXT)")
        conn.executemany("INSERT INTO real_positions VALUES (?,?,?)",
                         [("E.SH", 100, "u_a"), ("F.SZ", 200, "u_b"),
                          ("G.SH", 0, "u_b"), ("H.SH", 100, "u_other")])
        conn.commit()
        conn.close()
        self.pre.LIVE_DB = db
        held = self.pre._held_codes_from_live_db(["u_a", "u_b"])
        self.assertEqual(held, ["E.SH", "F.SZ"])

    def test_rebuild_stage_shares_precalc_and_persist_skips_old_copy(self):
        # 中文：两账号 staging 共享同一份 precalc，persist 不再写旧 carrier_precalc.json。
        d = tempfile.mkdtemp()
        main = os.path.join(d, "carrier_build")
        qg = os.path.join(main, "qmt_gateway")
        os.makedirs(os.path.join(main, "scripts"))
        os.makedirs(qg)
        with open(os.path.join(qg, "local_executor_precalc.json"), "w") as fh:
            fh.write('{"day":"20261218","precalc":{"600000.SH":{"x":1}}}')
        with open(os.path.join(qg, "local_executor_params.base.json"), "w") as fh:
            fh.write("{}")
        for snap in ("strategy_switches_snapshot.json", "live_rules_snapshot.json"):
            with open(os.path.join(qg, snap), "w") as fh:
                fh.write('{"stub": 1}')
        self.fan.MAIN_BUILD_DIR = main
        self.fan.DATA_DIR = d
        self.fan.WORK_ROOT = os.path.join(d, "carrier_work")
        for uid in ("u_a", "u_b"):
            acct = os.path.join(d, "accounts", uid)
            os.makedirs(acct)
            with open(os.path.join(acct, "carrier_params_runtime.json"), "w") as fh:
                json.dump({"params": {"symbols": [uid]}}, fh)
            work = self.fan.rebuild_stage(uid)
            staged = os.path.join(work, "qmt_gateway", "local_executor_precalc.json")
            self.assertEqual(open(staged, "rb").read(),
                             open(os.path.join(qg, "local_executor_precalc.json"), "rb").read())
            # 快照重建模板必须在 staging 里：rebuild_snapshots() 会读它们（漏拷 ⇒ FileNotFoundError）
            for snap in ("strategy_switches_snapshot.json", "live_rules_snapshot.json"):
                self.assertTrue(os.path.exists(os.path.join(work, "qmt_gateway", snap)), snap)
        # persist 不再写 accounts/<uid>/carrier_precalc.json
        acct = os.path.join(d, "accounts", "u_a")
        with open(os.path.join(acct, "carrier_precalc.json"), "w") as fh:
            fh.write('{"day":"20260101"}')
        os.remove(os.path.join(acct, "carrier_precalc.json"))
        work_a = self.fan.rebuild_stage("u_a")
        with open(os.path.join(work_a, "qmt_gateway", "local_executor_params.json"), "w") as fh:
            json.dump({"params": {"x": 1}}, fh)
        self.fan.persist_account_state("u_a", work_a)
        self.assertFalse(os.path.exists(os.path.join(acct, "carrier_precalc.json")))
        self.assertTrue(os.path.exists(os.path.join(acct, "carrier_params_runtime.json")))

    def test_merge_static_params_shared_order_and_t_macro_fields(self):
        # 中文：base→shared→account 合成顺序与 t_macro 字段级合并。
        # 2026-12-23：共享层只带纯市场六字段；残留 market_scale/account_scale
        # 在 shared 与账号 runtime 两处都被 T_MACRO_MARKET_FIELDS 过滤，
        # 账号自己的 market_scale/market_factor/account_scale 保留运行态值。
        base = {"params": {"t_macro": {"total_asset": 1, "market_scale": 0.5}}}
        shared = {"params": {
            "precalc": {"600000.SH": {"x": 1}},
            "flow_snapshot": {"day": "20261218", "baked_at": 1.0},
            "risk_list_dynamic": ["000001"],
            "t_macro_market": {"market_scale": 0.9, "account_scale": 0.7,
                               "index_change_pct": 0.2,
                               "market_state": "range"},
        }}
        runtime = {"params": {
            "precalc": {"OLD": {}},
            "flow_snapshot": {"day": "old"},
            "t_macro": {"total_asset": 123, "market_scale": 0.1,
                        "market_factor": 0.88, "account_scale": 0.66,
                        "t_pool_room": 50},
            "tp_plan": {"600000": {}},
        }}
        merged, _ = self.hr.merge_static_params(runtime, base, shared_doc=shared)
        p = merged["params"]
        self.assertEqual(p["precalc"], {"600000.SH": {"x": 1}})
        self.assertEqual(p["flow_snapshot"]["day"], "20261218")
        self.assertEqual(p["t_macro"]["total_asset"], 123)
        self.assertEqual(p["t_macro"]["t_pool_room"], 50)
        # 共享层残留的账户/有效缩放被过滤，账号运行态值保留（隔离）
        self.assertEqual(p["t_macro"]["market_scale"], 0.1)
        self.assertEqual(p["t_macro"]["market_factor"], 0.88)
        self.assertEqual(p["t_macro"]["account_scale"], 0.66)
        self.assertEqual(p["t_macro"]["index_change_pct"], 0.2)
        self.assertEqual(p["t_macro"]["market_state"], "range")
        self.assertEqual(p["t_macro_market"],
                         {"index_change_pct": 0.2, "market_state": "range"})
        self.assertEqual(p["tp_plan"], {"600000": {}})

    def test_shared_account_keys_disjoint(self):
        self.assertEqual(set(self.hr.SHARED_RUNTIME_KEYS) &
                         set(self.hr.ACCOUNT_RUNTIME_KEYS), set())
        self.assertIn("sell_obs_snapshot", self.hr.ACCOUNT_RUNTIME_KEYS)
        self.assertIn("precalc", self.hr.SHARED_RUNTIME_KEYS)

    def test_bake_t_macro_three_scales_from_own_account_and_isolation(self):
        """bake_t_macro 只从本账号 funds 写 market_factor/market_scale/account_scale。"""
        d = tempfile.mkdtemp()
        now_iso = datetime.now(timezone.utc).isoformat(timespec="seconds")
        old_live, old_uid = self.hr.T_ROUNDS_LIVE, self.hr.ACCOUNT_UID
        try:
            pa = os.path.join(d, "a.json")
            pb = os.path.join(d, "b.json")
            with open(pa, "w", encoding="utf-8") as fh:
                json.dump({"day": "20261223", "funds": {
                    "market_factor": 0.88, "market_scale": 0.77,
                    "account_scale": 0.66, "total_asset": 100000.0,
                    "t_at": now_iso}}, fh)
            with open(pb, "w", encoding="utf-8") as fh:
                json.dump({"day": "20261223", "funds": {
                    "market_factor": 0.11, "market_scale": 0.22,
                    "account_scale": 0.33, "total_asset": 200000.0,
                    "t_at": now_iso}}, fh)
            self.hr.T_ROUNDS_LIVE = pa
            self.hr.ACCOUNT_UID = "u_a"
            out_a = self.hr.bake_t_macro()
            self.hr.T_ROUNDS_LIVE = pb
            self.hr.ACCOUNT_UID = "u_b"
            out_b = self.hr.bake_t_macro()
            self.assertEqual(out_a["market_factor"], 0.88)
            self.assertEqual(out_a["market_scale"], 0.77)
            self.assertEqual(out_a["account_scale"], 0.66)
            self.assertEqual(out_a["total_asset"], 100000.0)
            self.assertEqual(out_b["market_factor"], 0.11)
            self.assertEqual(out_b["market_scale"], 0.22)
            self.assertEqual(out_b["account_scale"], 0.33)
            self.assertEqual(out_b["total_asset"], 200000.0)
        finally:
            self.hr.T_ROUNDS_LIVE = old_live
            self.hr.ACCOUNT_UID = old_uid

    # 缺 market_factor 时只留痕不伪造：market_factor/account_scale 键缺席。
    def test_bake_t_macro_missing_market_factor_traces_without_fabricating(self):
        import contextlib
        import io
        d = tempfile.mkdtemp()
        now_iso = datetime.now(timezone.utc).isoformat(timespec="seconds")
        old_live = self.hr.T_ROUNDS_LIVE
        try:
            path = os.path.join(d, "t.json")
            with open(path, "w", encoding="utf-8") as fh:
                json.dump({"day": "20261223", "funds": {
                    "market_scale": 0.5, "t_at": now_iso}}, fh)
            self.hr.T_ROUNDS_LIVE = path
            buf = io.StringIO()
            with contextlib.redirect_stdout(buf):
                out = self.hr.bake_t_macro()
            self.assertIn("HOTRELOAD_T_MACRO_NO_MARKET_FACTOR", buf.getvalue())
            self.assertNotIn("market_factor", out)
            self.assertNotIn("account_scale", out)
            self.assertEqual(out["market_scale"], 0.5)
        finally:
            self.hr.T_ROUNDS_LIVE = old_live

    def test_bake_shared_writes_doc_and_blocks_stale(self):
        # 中文：共享烘焙写出 carrier_shared.json（含 shared_day/shared_hash）。
        d = tempfile.mkdtemp()
        build = os.path.join(d, "build")
        os.makedirs(os.path.join(build, "qmt_gateway"))
        os.makedirs(os.path.join(d, "accounts", "u_1"))
        os.makedirs(os.path.join(d, "carrier_shared"))
        self.hr.DATA_DIR = d
        self.hr.BUILD_DIR = build
        self.hr.MAIN_BUILD_DIR = build
        self.hr.SHARED_DIR = os.path.join(d, "carrier_shared")
        self.hr.SHARED_DOC_PATH = os.path.join(self.hr.SHARED_DIR, "carrier_shared.json")
        self.hr.SHARED_LOCK_PATH = os.path.join(self.hr.SHARED_DIR, "carrier_hot_reload_shared.lock")
        today = datetime.now(timezone(timedelta(hours=8))).strftime("%Y%m%d")
        with open(os.path.join(build, "qmt_gateway", "precalc_status.json"), "w") as fh:
            json.dump({"day": today, "bar_ok": 1, "coverage": 100,
                       "reason": ""}, fh)
        self.hr._read_json = lambda p, default=None: (
            json.load(open(p)) if os.path.exists(p) else default)
        self.hr.load_precalc = lambda: ({"day": today, "count": 1},
                                        {"600000.SH": {"x": 1, "prev_close": 9.9}})
        self.hr.load_sector_map = lambda: ({"day": today, "count": 1},
                                           {"600000": "bank"})
        self.hr.bake_sector_trend = lambda: (today, {"bank": {"state": "offense"}})
        self.hr.bake_flow_snapshot = lambda current=None: (
            {"day": today, "baked_at": 100.0}, True)
        self.hr._shared_risk_list = lambda day, prev, static_params=None: (["000001"], "2026-12-18", True)
        self.hr.merge_side_policy = lambda cur, latest, req, now: {"enabled": True}
        self.hr._shared_t_macro_market = lambda day, flow_snapshot=None: {"index_change_pct": 0.2}
        self.hr.SIDE_POLICY_LATEST = os.path.join(d, "market_side_policy.json")
        self.hr.SIDE_POLICY_REQ = os.path.join(d, "req.json")
        rc = self.hr.bake_shared()
        self.assertEqual(rc, 0)
        doc = json.load(open(self.hr.SHARED_DOC_PATH))
        self.assertEqual(doc["shared_day"], today)
        self.assertIn("shared_hash", doc)
        self.assertEqual(doc["params"]["precalc"],
                         {"600000.SH": {"x": 1, "prev_close": 9.9}})
        self.assertEqual(doc["params"]["sector_state"], {"bank": "offense"})
        self.assertEqual(doc["params"]["risk_list_dynamic"], ["000001"])
        self.assertTrue(os.path.exists(os.path.join(build, "qmt_gateway",
                                                    "carrier_shared.json")))

    def test_bake_shared_stale_sector_map_bakes_empty_not_stale(self):
        # 中文：板块连接键过期时烘空表弃权（打 STALE 读数），绝不拿昨日表冒充今日、也不阻断整轮。
        import contextlib
        import io
        d = tempfile.mkdtemp()
        build = os.path.join(d, "build")
        os.makedirs(os.path.join(build, "qmt_gateway"))
        os.makedirs(os.path.join(d, "carrier_shared"))
        self.hr.DATA_DIR = d
        self.hr.BUILD_DIR = build
        self.hr.SHARED_DIR = os.path.join(d, "carrier_shared")
        self.hr.SHARED_DOC_PATH = os.path.join(self.hr.SHARED_DIR, "carrier_shared.json")
        self.hr.SHARED_LOCK_PATH = os.path.join(self.hr.SHARED_DIR, "shared.lock")
        self.hr.SIDE_POLICY_LATEST = os.path.join(d, "latest.json")
        self.hr.SIDE_POLICY_REQ = os.path.join(d, "req.json")
        today = datetime.now(timezone(timedelta(hours=8))).strftime("%Y%m%d")
        self.hr._read_json = lambda p, default=None: (
            json.load(open(p)) if os.path.exists(p) else default)
        self.hr.load_precalc = lambda: ({"day": today, "count": 1}, {"600000.SH": {}})
        self.hr.load_sector_map = lambda: ({"day": "20261211", "count": 1},
                                           {"600000": "bank"})
        self.hr.bake_sector_trend = lambda: (today, {"bank": {"state": "offense"}})
        self.hr.bake_flow_snapshot = lambda current=None: ({"day": "20261217", "baked_at": 100.0}, True)
        self.hr._shared_risk_list = lambda day, prev, static_params=None: (["000001"], "2026-12-19", True)
        self.hr._shared_t_macro_market = lambda day, flow_snapshot=None: {"index_change_pct": 0.2}
        self.hr.merge_side_policy = lambda cur, latest, req, now: {"enabled": True, "day": today}
        self.hr.runtime_side_policy_enabled = lambda: True
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            rc = self.hr.bake_shared()
        self.assertEqual(rc, 0)
        self.assertIn("HOTRELOAD_SHARED_SECTOR_MAP_STALE", buf.getvalue())
        self.assertIn("HOTRELOAD_SHARED_FLOW_STALE", buf.getvalue())
        doc = json.load(open(self.hr.SHARED_DOC_PATH, encoding="utf-8"))
        self.assertEqual(doc["params"]["sector_map"], {})
        self.assertEqual(doc["params"]["sector_state_map"], {})
        self.assertEqual(doc["params"]["flow_snapshot"]["day"], "20261217")

    def test_bake_shared_order_and_fail_fast_no_write(self):
        """共享烘焙顺序固定 flow→risk→t_macro→side；任一段失败 die 且不覆盖旧产物。"""
        import contextlib
        import io
        d = tempfile.mkdtemp()
        build = os.path.join(d, "build")
        os.makedirs(os.path.join(build, "qmt_gateway"))
        os.makedirs(os.path.join(d, "carrier_shared"))
        self.hr.DATA_DIR = d
        self.hr.BUILD_DIR = build
        self.hr.MAIN_BUILD_DIR = build
        self.hr.SHARED_DIR = os.path.join(d, "carrier_shared")
        self.hr.SHARED_DOC_PATH = os.path.join(self.hr.SHARED_DIR, "carrier_shared.json")
        self.hr.SHARED_LOCK_PATH = os.path.join(self.hr.SHARED_DIR, "shared.lock")
        self.hr.SIDE_POLICY_LATEST = os.path.join(d, "latest.json")
        self.hr.SIDE_POLICY_REQ = os.path.join(d, "req.json")
        today = datetime.now(timezone(timedelta(hours=8))).strftime("%Y%m%d")
        order = []
        self.hr.load_precalc = lambda: ({"day": today, "count": 1}, {"600000.SH": {}})
        self.hr.load_sector_map = lambda: ({"day": today, "count": 1}, {"600000": "bank"})
        self.hr.bake_sector_trend = lambda: (today, {"bank": {"state": "offense"}})
        def _flow(current=None):
            order.append("flow")
            return {"day": today, "baked_at": 100.0}, True
        self.hr.bake_flow_snapshot = _flow
        self.hr._shared_risk_list = lambda day, prev, static_params=None: (
            order.append("risk") or (["000001"], "%s-%s-%s" % (today[:4], today[4:6], today[6:8]), True))
        self.hr._shared_t_macro_market = lambda day, flow_snapshot=None: (
            order.append("t_macro") or {"index_change_pct": 0.2})
        self.hr.merge_side_policy = lambda cur, latest, req, now: (
            order.append("side") or {"enabled": True, "day": today})
        self.hr.runtime_side_policy_enabled = lambda: True
        rc = self.hr.bake_shared()
        self.assertEqual(rc, 0)
        self.assertEqual(order, ["flow", "risk", "t_macro", "side"])
        # 失败段：写入哨兵后让 t_macro 抛错，旧文件必须原样保留（不半旧下发）。
        old_doc = json.load(open(self.hr.SHARED_DOC_PATH, encoding="utf-8"))
        order.clear()

        def _boom(day, flow_snapshot=None):
            order.append("t_macro")
            raise RuntimeError("boom")
        self.hr._shared_t_macro_market = _boom
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            with self.assertRaises(SystemExit):
                self.hr.bake_shared()
        self.assertIn("shared_tmacro_failed", buf.getvalue())
        after = json.load(open(self.hr.SHARED_DOC_PATH, encoding="utf-8"))
        self.assertEqual(after["shared_hash"], old_doc["shared_hash"])
        self.assertEqual(after["shared_day"], old_doc["shared_day"])

    def test_shared_t_macro_market_default_only_and_fallback(self):
        """t_macro 市场字段只认 DEFAULT 账号；asof=t_at or at；market_state 缺失回落 flow。

        2026-12-23：共享层只带六枚纯市场事实，绝不携带 market_scale /
        market_factor / account_scale 等账号或有效缩放读数。
        """
        d = tempfile.mkdtemp()
        self.hr.DATA_DIR = d
        self.hr.DEFAULT_ACCOUNT_UID = "u_default"
        acct = os.path.join(d, "accounts", "u_default")
        other = os.path.join(d, "accounts", "u_other")
        os.makedirs(acct)
        os.makedirs(other)
        now_iso = datetime.now(timezone.utc).isoformat(timespec="seconds")
        with open(os.path.join(acct, "t_rounds_live.json"), "w", encoding="utf-8") as fh:
            json.dump({"day": "20261219",
                       "funds": {"market_scale": 0.8, "account_scale": 0.5,
                                 "index_change_pct": 0.3,
                                 "index_source": "sina", "t_at": now_iso,
                                 "at": "1999-01-01T00:00:00+00:00"}}, fh)
        with open(os.path.join(other, "t_rounds_live.json"), "w", encoding="utf-8") as fh:
            json.dump({"day": "20261219",
                       "funds": {"market_state": "bull", "t_at": now_iso}}, fh)
        import time as _time
        flow = {"day": "20261219", "baked_at": _time.time() - 100,
                "market_state": "range"}
        out = self.hr._shared_t_macro_market("20261219", flow)
        self.assertEqual(set(out.keys()),
                         set(self.hr.T_MACRO_MARKET_FIELDS))
        self.assertNotIn("market_scale", out)
        self.assertNotIn("market_factor", out)
        self.assertNotIn("account_scale", out)
        self.assertEqual(out["index_change_pct"], 0.3)
        self.assertEqual(out["index_source"], "sina")
        self.assertEqual(out["asof"], now_iso)  # t_at 优先于 at
        self.assertIn("asof_age_sec", out)
        self.assertEqual(out["market_state"], "range")  # 回落共享 flow，不读 other
        self.assertLessEqual(out["market_state_age_sec"], 3600.0)
        # 回落年龄 > 3600s：不写 age（不伪造新鲜度），但保留 state；留痕。
        flow_stale = {"day": "20261219", "baked_at": _time.time() - 4000,
                      "market_state": "range"}
        out2 = self.hr._shared_t_macro_market("20261219", flow_stale)
        self.assertEqual(out2.get("market_state"), "range")
        self.assertNotIn("market_state_age_sec", out2)
        # DEFAULT 缺失：不回退其它账号（字段缺席）。
        os.remove(os.path.join(acct, "t_rounds_live.json"))
        out3 = self.hr._shared_t_macro_market("20261219", None)
        self.assertEqual(out3, {})

    # 中文：共享产物缺失/跨日时 load_shared_doc 必须 fail-fast（die 非零）。
    def test_load_shared_doc_stale_and_missing_fail_fast(self):
        import contextlib
        import io
        d = tempfile.mkdtemp()
        build = os.path.join(d, "build")
        os.makedirs(os.path.join(build, "qmt_gateway"))
        self.hr.BUILD_DIR = build
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            with self.assertRaises(SystemExit):
                self.hr.load_shared_doc()
        self.assertIn("shared_doc_missing", buf.getvalue())
        with open(os.path.join(build, "qmt_gateway", "carrier_shared.json"),
                  "w", encoding="utf-8") as fh:
            json.dump({"shared_day": "20000101", "params": {}}, fh)
        buf2 = io.StringIO()
        with contextlib.redirect_stdout(buf2):
            with self.assertRaises(SystemExit):
                self.hr.load_shared_doc()
        self.assertIn("shared_doc_stale", buf2.getvalue())

    # 中文：昨日 precalc 必须留 WARN 读数（HOTRELOAD_PRECALC_STALE）并降级。
    def test_load_precalc_yesterday_warns(self):
        import contextlib
        import io
        d = tempfile.mkdtemp()
        os.makedirs(os.path.join(d, "qmt_gateway"))
        yday = (datetime.now(timezone(timedelta(hours=8))) - timedelta(days=1)).strftime("%Y%m%d")
        with open(os.path.join(d, "qmt_gateway", "local_executor_precalc.json"), "w") as fh:
            json.dump({"day": yday, "precalc": {"600000.SH": {"a": 1}}}, fh)
        cwd = os.getcwd()
        buf = io.StringIO()
        try:
            os.chdir(d)
            with contextlib.redirect_stdout(buf):
                self.hr.load_precalc()
        finally:
            os.chdir(cwd)
        self.assertIn("HOTRELOAD_PRECALC_STALE day=%s" % yday, buf.getvalue())

    # 中文：盘前共享 pregen 同步默认账号运行态种子并打 PREGEN_SYNC_ACCOUNT_RUNTIME 读数。
    def test_pregen_sync_default_account_runtime(self):
        import contextlib
        import io
        d = tempfile.mkdtemp()
        self.pre.DATA_DIR = d
        self.pre.DEFAULT_ACCOUNT_UID = "u_default"
        acct = os.path.join(d, "accounts", "u_default")
        os.makedirs(acct)
        target = os.path.join(acct, "carrier_params_runtime.json")
        with open(target, "w", encoding="utf-8") as fh:
            json.dump({"strategy_version": "v1",
                       "params": {"tp_plan": {"600000": {}},
                                  "symbols": ["OLD"]}}, fh)
        main_params = {"hot_pool": {"bullish": {}},
                       "industry_map": {"600000": "bank"},
                       "concept_map": {"600000": "bank"},
                       "precalc": {"600000.SH": {"x": 1}},
                       "account": "should_not_copy"}
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            ok = self.pre._sync_default_account_runtime(
                main_params, ["000001.SZ", "600000.SH"])
        self.assertTrue(ok)
        self.assertIn("PREGEN_SYNC_ACCOUNT_RUNTIME uid=u_default", buf.getvalue())
        doc = json.load(open(target, encoding="utf-8"))
        p = doc["params"]
        self.assertEqual(p["symbols"], ["000001.SZ", "600000.SH"])
        self.assertEqual(p["tp_plan"], {"600000": {}})  # 旧运行态键保留
        self.assertEqual(p["industry_map"], {"600000": "bank"})
        self.assertEqual(p["concept_map"], {"600000": "bank"})
        self.assertEqual(p["precalc"], {"600000.SH": {"x": 1}})
        self.assertNotIn("account", p)  # 只同步种子，不搬账号私有键
        self.assertFalse(os.path.exists(target + ".tmp"))

    def test_install_ps1_keeps_one_pre_pkginstall_backup(self):
        path = os.path.join(REPO, "deploy", "qmt-friend", "install.ps1")
        with open(path, encoding="utf-8-sig") as fh:
            src = fh.read()
        self.assertIn("STEP4_BACKUP_PRUNE", src)
        self.assertIn('backups\\pre-pkginstall', src)
        self.assertIn("Move-Item $bk.FullName", src)
        # BOM 必须保留（PS5.1 中文注释/真实文件名）
        with open(path, "rb") as fh:
            self.assertEqual(fh.read(3), b"\xef\xbb\xbf")

    def test_account_bake_no_longer_writes_risk_list_llm(self):
        path = os.path.join(SCRIPTS, "carrier_hot_reload_gz.py")
        src = open(path, encoding="utf-8").read()
        start = src.index("def _main_impl(")
        end = src.index("\ndef ", start + 10)
        body = src[start:end]
        # 写盘与调用 gen_carrier_risk_list 的旧代码都在注释里提到，判据用代码行形态。
        off_lines = [ln for ln in body.splitlines()
                     if "risk_list_llm.json" in ln and "open(" in ln]
        self.assertEqual(off_lines, [])
        call_lines = [ln for ln in body.splitlines()
                      if "gen_carrier_risk_list.py" in ln and "subprocess" in ln]
        self.assertEqual(call_lines, [])


if __name__ == "__main__":
    unittest.main()
