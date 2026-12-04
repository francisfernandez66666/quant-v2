# test_carrier_multitenant_20261202.py — §POSITION-LAYER A1/A2（§285/§286 的行为腿）。
#
# 靶子（都只有"跑起来才看得出"的形态）：
#   ① `--account-uid` 必须压过环境变量，且路径/状态/锁/命名空间**全部**跟着它走
#      （改三处漏一处不会报错，只会静默读到另一个账号的数）；
#   ② 发布指纹 `carrier_hotreload_<uid>.sha` 不许跨账号继承（朋友的账号读到运营的指纹
#      ⇒ 首轮空转 ⇒ 盒子永远拿不到自己的载体）；旧扁平文件名只给运营账号迁移期读一次；
#   ③ 产物/URL/manifest 必须落本账号命名空间；运营账号额外留一份旧扁平副本；
#   ④ 版本号分配器在**共享** out_dir 里跨进程唯一（占位件 O_EXCL），号不许带 uid；
#   ⑤ staging 树白名单复制（.py/.json），`.db`/`__pycache__` 一个字节都不许进；
#   ⑥ staging 真隔离：重建 staging 不动主仓 `local_executor_params.json` 的字节。
#
# 夹具纪律：全部临时树 + addCleanup(shutil.rmtree)。

import datetime
import hashlib
import importlib.util
import json
import os
import shutil
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
SCRIPTS = os.path.join(REPO, "scripts")
HOTRELOAD = os.path.join(SCRIPTS, "carrier_hot_reload_gz.py")
FANOUT = os.path.join(SCRIPTS, "carrier_bake_fanout_gz.py")
ADMIN = "u_1785377969825355000"


def _load(path, name, argv=(), env=None):
    """按 (argv, env) 重新 import 一次模块——`ACCOUNT_UID` 是 import 期求值的。"""
    saved_argv = list(sys.argv)
    sys.argv = ["prog"] + list(argv)
    try:
        with mock.patch.dict(os.environ, env or {}, clear=False):
            spec = importlib.util.spec_from_file_location(name, path)
            mod = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(mod)
            return mod
    finally:
        sys.argv = saved_argv


class CarrierMultitenantBakeTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(prefix="mt_bake_")
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        self.carrier = os.path.join(self.dir, "pkg")
        os.makedirs(self.carrier, exist_ok=True)
        self.env = {"QUANT_DATA_DIR": self.dir, "CARRIER_DIR": self.carrier}

    # ---- ① 参数化 ---------------------------------------------------------
    def test_account_uid_flag_beats_env(self):
        mod = _load(HOTRELOAD, "hr_flag", argv=["--account-uid", "u_cli"],
                    env=dict(self.env, ACCOUNT_UID="u_env"))
        self.assertEqual(mod.ACCOUNT_UID, "u_cli")
        self.assertTrue(mod.STATE.endswith("carrier_hotreload_u_cli.sha"), mod.STATE)
        self.assertIn("u_cli", mod.HOTRELOAD_LOCK)
        self.assertEqual(mod.PUB_DIR, os.path.join(self.carrier, "u_cli"))

    def test_env_owner_uid_still_accepted_as_legacy_port(self):
        mod = _load(HOTRELOAD, "hr_legacy_env", env=dict(self.env, OWNER_UID="u_old"))
        self.assertEqual(mod.ACCOUNT_UID, "u_old")
        # 模块里只剩一个变量名：老名不再存在（存在就是两本账的入口）。
        self.assertFalse(hasattr(mod, "OWNER_UID"))

    def test_default_account_is_admin(self):
        mod = _load(HOTRELOAD, "hr_default", env=dict(self.env))
        self.assertEqual(mod.ACCOUNT_UID, ADMIN)

    # ---- ② 状态隔离 -------------------------------------------------------
    def test_state_does_not_leak_across_accounts(self):
        a = _load(HOTRELOAD, "hr_a", env=self.env)
        a.STATE = os.path.join(self.dir, "carrier_hotreload_u_a.sha")
        a.state_sha_write("shaA")
        self.assertEqual(a.state_sha_read(), "shaA")
        b = _load(HOTRELOAD, "hr_b", env=self.env)
        b.STATE = os.path.join(self.dir, "carrier_hotreload_u_b.sha")
        self.assertEqual(b.state_sha_read(), "", "B must not inherit A's fingerprint")

    def test_legacy_flat_state_read_only_by_admin(self):
        with open(os.path.join(self.dir, "carrier_hotreload_gz.sha"), "w") as fh:
            fh.write("legacy")
        admin = _load(HOTRELOAD, "hr_admin_legacy", env=self.env)
        admin.LEGACY_STATE = os.path.join(self.dir, "carrier_hotreload_gz.sha")
        admin.STATE = os.path.join(self.dir, "carrier_hotreload_%s.sha" % ADMIN)
        self.assertEqual(admin.state_sha_read(), "legacy")
        friend = _load(HOTRELOAD, "hr_friend_legacy",
                       env=dict(self.env, ACCOUNT_UID="u_friend"))
        friend.LEGACY_STATE = os.path.join(self.dir, "carrier_hotreload_gz.sha")
        friend.STATE = os.path.join(self.dir, "carrier_hotreload_u_friend.sha")
        self.assertEqual(friend.state_sha_read(), "",
                         "a friend account must never borrow the flat admin state")

    # ---- ③ 命名空间 -------------------------------------------------------
    def _artifact(self):
        path = os.path.join(self.dir, "art.py")
        with open(path, "w") as fh:
            fh.write("PARAMS = {'a': 1}\n")
        return path

    def test_publish_lands_in_account_namespace(self):
        # 朋友账号：产物只落 u_friend/，manifest 三键都指向它，扁平目录一个字节都不动。
        mod = _load(HOTRELOAD, "hr_pub_friend",
                    env=dict(self.env, ACCOUNT_UID="u_friend"))
        art = self._artifact()
        manifest = mod.publish_carrier(art, "v101-20261202", "deadbeef", True)
        self.assertIn("/leg/carrier/u_friend/qmt_internal_strategy_v101-20261202.py",
                      manifest["artifact_url"])
        self.assertEqual(manifest["owner_user_id"], "u_friend")
        self.assertEqual(manifest["user_id"], "u_friend")
        self.assertTrue(os.path.exists(os.path.join(
            self.carrier, "u_friend", "qmt_internal_strategy_v101-20261202.py")))
        self.assertFalse(os.path.exists(os.path.join(
            self.carrier, "qmt_internal_strategy_v101-20261202.py")),
            "a friend account must not write the admin flat namespace")
        with open(os.path.join(self.dir, "accounts", "u_friend",
                               "carrier_manifest.json")) as fh:
            self.assertEqual(json.load(fh), manifest)

    def test_admin_keeps_legacy_flat_copy(self):
        mod = _load(HOTRELOAD, "hr_pub_admin", env=self.env)
        mod.publish_carrier(self._artifact(), "v102-20261202", "cafe", False)
        self.assertTrue(os.path.exists(os.path.join(
            self.carrier, ADMIN, "qmt_internal_strategy_v102-20261202.py")))
        self.assertTrue(os.path.exists(os.path.join(
            self.carrier, "qmt_internal_strategy_v102-20261202.py")))

    def test_two_accounts_publish_different_urls_and_bytes(self):
        # D2 行为腿：同一版本号的两个账号必须是**两份独立字节**，URL 互不含对方的 uid。
        a = _load(HOTRELOAD, "hr_pub_a", env=dict(self.env, ACCOUNT_UID="u_a"))
        b = _load(HOTRELOAD, "hr_pub_b", env=dict(self.env, ACCOUNT_UID="u_b"))
        art_a = os.path.join(self.dir, "a.py")
        art_b = os.path.join(self.dir, "b.py")
        with open(art_a, "w") as fh:
            fh.write("PARAMS = {'symbols': ['600519.SH']}\n")
        with open(art_b, "w") as fh:
            fh.write("PARAMS = {'symbols': ['000001.SZ']}\n")
        ma = a.publish_carrier(art_a, "v103-20261202", "s1", False)
        mb = b.publish_carrier(art_b, "v103-20261202", "s2", False)
        self.assertNotIn("u_a", mb["artifact_url"])
        self.assertNotIn("u_b", ma["artifact_url"])
        pa = os.path.join(self.carrier, "u_a", "qmt_internal_strategy_v103-20261202.py")
        pb = os.path.join(self.carrier, "u_b", "qmt_internal_strategy_v103-20261202.py")
        self.assertNotEqual(hashlib.sha256(open(pa, "rb").read()).hexdigest(),
                            hashlib.sha256(open(pb, "rb").read()).hexdigest())

    # ---- ④ 版本号分配器 ---------------------------------------------------
    def test_allocate_version_is_unique_even_without_release(self):
        out = os.path.join(self.dir, "out")
        v1, res1 = _load(HOTRELOAD, "hr_ver1", env=self.env).allocate_version(
            out, "v100-20261202", "20261202")
        self.assertEqual(v1, "v101-20261202")
        mod = _load(HOTRELOAD, "hr_ver2", env=self.env)
        v2, res2 = mod.allocate_version(out, "v100-20261202", "20261202")
        self.assertEqual(v2, "v102-20261202",
                         "an unreleased reservation must still block reuse")
        self.assertTrue(os.path.exists(res1) and os.path.exists(res2))
        mod.release_version(res1)
        v3, _res3 = mod.allocate_version(out, "v100-20261202", "20261202")
        self.assertEqual(v3, "v101-20261202", "released numbers become reusable")

    def test_out_dir_has_no_account_uid(self):
        src = open(HOTRELOAD, encoding="utf-8").read()
        self.assertIn('"/var/lib/quant-trading-v2/carrier_build_out"', src,
                      "the version allocator dir must stay shared (global versions)")

    # ---- side-policy 根目录兜底只给运营账号 -------------------------------
    def test_side_state_root_fallback_admin_only(self):
        root_req = os.path.join(self.dir, "side_policy_urgent.req")
        with open(root_req, "w") as fh:
            fh.write("{}")
        admin = _load(HOTRELOAD, "hr_side_admin", env=self.env)
        self.assertEqual(admin.SIDE_POLICY_REQ, root_req)
        friend = _load(HOTRELOAD, "hr_side_friend",
                       env=dict(self.env, ACCOUNT_UID="u_friend"))
        self.assertNotEqual(friend.SIDE_POLICY_REQ, root_req,
                            "a friend must not consume the admin 13:00 request")


class CarrierFanoutWorkspaceTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(prefix="mt_fanout_")
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        self.main = os.path.join(self.dir, "carrier_build")
        self.qg = os.path.join(self.main, "qmt_gateway")
        os.makedirs(self.qg)
        # 派生脚本必须随 staging 复制（它们按自己的 __file__ 推 ROOT）。
        os.makedirs(os.path.join(self.main, "scripts"))
        self.mod = _load(FANOUT, "fanout_under_test")
        self.mod.MAIN_BUILD_DIR = self.main
        self.mod.DATA_DIR = self.dir
        self.mod.WORK_ROOT = os.path.join(self.dir, "carrier_work")
        self.mod.OUT_DIR = os.path.join(self.dir, "carrier_build_out")
        self.mod.AUTH = os.path.join(self.dir, "auth.json")

    def _write(self, name, body="x = 1\n"):
        path = os.path.join(self.qg, name)
        with open(path, "w") as fh:
            fh.write(body)
        return path

    def test_stage_whitelist_excludes_db_and_pycache(self):
        self._write("local_executor.py")
        self._write("local_executor_params.json", json.dumps({"params": {"symbols": ["600519.SH"]}}))
        self._write("local_executor_params.base.json", json.dumps({"params": {}}))
        self._write("live.db", "SQLITE")
        self._write("local_executor_precalc.json", json.dumps({"day": "20261202", "precalc": {}}))
        os.makedirs(os.path.join(self.qg, "__pycache__"))
        self._write(os.path.join("__pycache__", "x.pyc"), "PYC")
        os.makedirs(os.path.join(self.main, "scripts"), exist_ok=True)
        with open(os.path.join(self.main, "scripts", "build_local_executor.py"), "w") as fh:
            fh.write("# builder\n")
        work = self.mod.rebuild_stage("u_friend")
        staged = sorted(os.listdir(os.path.join(work, "qmt_gateway")))
        self.assertIn("local_executor.py", staged)
        self.assertIn("local_executor_params.base.json", staged)
        self.assertIn("local_executor_params.json", staged)
        self.assertNotIn("live.db", staged)
        self.assertNotIn("__pycache__", staged)
        # 预计算是账号级数据：朋友账号没有自己的快照时必须**缺席**（不是借运营账号那份）。
        self.assertNotIn("local_executor_precalc.json", staged)
        # 派生脚本必须随 staging 一起过去（否则它们按自己的 __file__ 回头读写主仓）。
        self.assertTrue(os.path.exists(os.path.join(
            work, "scripts", "build_local_executor.py")))

    def test_friend_runtime_params_come_from_own_snapshot(self):
        self._write("local_executor_params.base.json", json.dumps({"params": {"keep": "base"}}))
        self._write("local_executor_params.json", json.dumps({"params": {"keep": "admin"}}))
        acct = os.path.join(self.dir, "accounts", "u_friend")
        os.makedirs(acct)
        with open(os.path.join(acct, "carrier_params_runtime.json"), "w") as fh:
            json.dump({"params": {"keep": "friend"}}, fh)
        work = self.mod.rebuild_stage("u_friend")
        with open(os.path.join(work, "qmt_gateway", "local_executor_params.json")) as fh:
            self.assertEqual(json.load(fh)["params"]["keep"], "friend")

    def test_admin_reads_main_runtime_even_with_a_stale_snapshot(self):
        """运营账号恒读主仓：pregen 写的就是主仓那份（池/桶/预计算），读快照会把它冻住。

        上线第二天才会显形的那种缺陷：第一轮 snapshot == 主仓，看不出区别；第二轮起
        主仓的监视池更新就再也进不了 staging。
        """
        self._write("local_executor_params.base.json", json.dumps({"params": {"keep": "base"}}))
        self._write("local_executor_params.json", json.dumps({"params": {"keep": "admin"}}))
        self._write("local_executor_precalc.json", json.dumps({"day": "20261202", "precalc": {"600000": {}}}))
        acct = os.path.join(self.dir, "accounts", ADMIN)
        os.makedirs(acct)
        with open(os.path.join(acct, "carrier_params_runtime.json"), "w") as fh:
            json.dump({"params": {"keep": "stale"}}, fh)
        with open(os.path.join(acct, "carrier_precalc.json"), "w") as fh:
            json.dump({"day": "20260101", "precalc": {}}, fh)
        work = self.mod.rebuild_stage(ADMIN)
        with open(os.path.join(work, "qmt_gateway", "local_executor_params.json")) as fh:
            self.assertEqual(json.load(fh)["params"]["keep"], "admin")
        with open(os.path.join(work, "qmt_gateway", "local_executor_precalc.json")) as fh:
            self.assertEqual(json.load(fh)["day"], "20261202",
                             "运营账号的预计算必须取主仓当日那份，不是旧快照")

    def test_stage_rebuild_leaves_main_tree_byte_identical(self):
        self._write("local_executor_params.base.json", json.dumps({"params": {"a": 0}}))
        self._write("local_executor_params.json", json.dumps({"params": {"a": 1}}))
        before = hashlib.sha256(
            open(os.path.join(self.qg, "local_executor_params.json"), "rb").read()).hexdigest()
        self.mod.rebuild_stage("u_a")
        after = hashlib.sha256(
            open(os.path.join(self.qg, "local_executor_params.json"), "rb").read()).hexdigest()
        self.assertEqual(before, after, "staging must never mutate the shared tree")

    def test_accounts_with_carrier_needs_enabled_qmt(self):
        # section HIGH-CHURN-FIX 13.4: enabled alone is no longer enough.
        # A non-loopback gateway_url is the physical-box evidence; loopback needs a
        # fresh heartbeat file (see the next two cases).
        cfg = {"configs": [
            {"key": "quant_config_json_v1", "user_id": "u_on",
             "value": json.dumps({"qmt": {"enabled": True,
                                          "gateway_url": "http://10.77.0.2:8789"}})},
            {"key": "quant_config_json_v1", "user_id": "u_off",
             "value": json.dumps({"qmt": {"enabled": False,
                                          "gateway_url": "http://10.77.0.2:8789"}})},
            {"key": "quant_config_json_v1", "user_id": "u_loop",
             "value": json.dumps({"qmt": {"enabled": True,
                                          "gateway_url": "http://127.0.0.1:8789"}})},
            {"key": "other_key", "user_id": "u_other", "value": "{}"},
        ]}
        with open(self.mod.AUTH, "w") as fh:
            json.dump(cfg, fh)
        self.assertEqual(self.mod.accounts_with_carrier(), ["u_on"])

    def test_accounts_with_carrier_accepts_box_heartbeat_evidence(self):
        """Loopback gateway + fresh heartbeat at => eligible (the ops account shape)."""
        cfg = {"configs": [
            {"key": "quant_config_json_v1", "user_id": "u_ops",
             "value": json.dumps({"qmt": {"enabled": True,
                                          "gateway_url": "http://127.0.0.1:8789"}})},
        ]}
        with open(self.mod.AUTH, "w") as fh:
            json.dump(cfg, fh)
        acct = os.path.join(self.dir, "accounts", "u_ops")
        os.makedirs(acct, exist_ok=True)
        now = datetime.datetime.now(datetime.timezone.utc).isoformat()
        with open(os.path.join(acct, "box_heartbeat.json"), "w") as fh:
            json.dump({"at": now}, fh)
        self.assertEqual(self.mod.accounts_with_carrier(), ["u_ops"])

    def test_accounts_with_carrier_rejects_stale_heartbeat(self):
        """Stale `at` but FRESH file mtime => NOT eligible (never fall back to mtime)."""
        cfg = {"configs": [
            {"key": "quant_config_json_v1", "user_id": "u_stale",
             "value": json.dumps({"qmt": {"enabled": True,
                                          "gateway_url": "http://127.0.0.1:8789"}})},
        ]}
        with open(self.mod.AUTH, "w") as fh:
            json.dump(cfg, fh)
        acct = os.path.join(self.dir, "accounts", "u_stale")
        os.makedirs(acct, exist_ok=True)
        stale = (datetime.datetime.now(datetime.timezone.utc) -
                 datetime.timedelta(days=15)).isoformat()
        with open(os.path.join(acct, "box_heartbeat.json"), "w") as fh:
            json.dump({"at": stale}, fh)
        self.assertEqual(self.mod.accounts_with_carrier(), [])

    def test_accounts_with_carrier_fails_closed_without_auth(self):
        with self.assertRaises(SystemExit) as ctx:
            self.mod.accounts_with_carrier()
        self.assertEqual(ctx.exception.code, 2)


class CarrierManifestOwnershipTest(unittest.TestCase):
    """§285 ⑫（D2 负锁）：盒子只接受**属于本机账号**的清单。

    一台盒子只服务一个资金账号（N1）。清单的 `owner_user_id`/`user_id` 是"这批参数是谁的"
    唯一凭证；拿到别人账号的字节＝把别人的持仓/止盈计划烘进自己的实盘。
    口径三态：声明了且相等 ⇒ 通过；声明了但不等 ⇒ 拒（`manifest_account_mismatch`）；
    本机配置没声明 ⇒ 跳过比对（老单账号形态）——"没声明"不等于"声明了别人的"。
    """

    def setUp(self):
        sys.path.insert(0, GATEWAY)
        import carrier_updater as cu

        self.cu = cu
        self.dir = tempfile.mkdtemp(prefix="mt_manifest_")
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        self.cfg = os.path.join(self.dir, "config.xt.json")
        with open(self.cfg, "w") as fh:
            json.dump({"token": "T", "owner_user_id": "u_box", "report_url": "http://x.invalid",
                       "carrier_state_dir": self.dir}, fh)

    def _fetch(self, **manifest):
        doc = {"ok": True, "strategy_version": "v1", "strategy_sha256": "ab"}
        doc.update(manifest)

        def transport(method, url, token, body):
            return 200, json.dumps(doc).encode()

        u = self.cu.CarrierUpdater(self.cfg, transport=transport, runner=lambda argv: (0, ""))
        return u.fetch_manifest(), u.manifest_error

    def test_foreign_manifest_is_rejected(self):
        got, why = self._fetch(owner_user_id="u_someone_else")
        self.assertIsNone(got)
        self.assertEqual(why, "manifest_account_mismatch")

    def test_own_manifest_passes(self):
        got, why = self._fetch(owner_user_id="u_box", user_id="u_box")
        self.assertIsNotNone(got)
        self.assertEqual(why, "")

    def test_undeclared_ownership_passes(self):
        got, _why = self._fetch()
        self.assertIsNotNone(got)


class CarrierUrgentDirtyTableTest(unittest.TestCase):
    """§POSITION-LAYER A7-12：根级脏表的消费方（fan-out --urgent）。

    四条语义都是"错了会静默"的形状：
      ① 先落 `taken` 快照 seq，再动手（宁重复一次，不丢请求）；
      ② 只有"已收尾"才直接退（market 落下 + accounts 清空）；**同一 seq 仍有待处理项＝上次
         跑到一半被打断，必须重来**（2026-12-04 §URGENT-EDGE：`>=` 会永久吞掉这条请求）；
      ③ 成功后按 seq 比对重写剩余条目（期间有新 seq 进来则保留新的那份）；
      ④ 失败 ⇒ 把失败账号与 market 旗标留在脏表里，taken 删除（下一轮继续）。
    """

    def setUp(self):
        self.mod = _load(FANOUT, "fanout_urgent_under_test")
        self.dir = tempfile.mkdtemp(prefix="mt_urgent_")
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        self.mod.DATA_DIR = self.dir
        self.mod.URGENT_PATH = os.path.join(self.dir, "carrier_urgent.json")
        self.mod.URGENT_TAKEN = os.path.join(self.dir, "carrier_urgent.taken.json")
        self.calls = []
        self.rc = 0
        self.mod.bake_one = self._fake_bake

    def _fake_bake(self, uid, timeout_sec, extra_args):
        self.calls.append(uid)
        return self.rc if callable(self.rc) is False else self.rc(uid)

    def _write_urgent(self, doc):
        with open(self.mod.URGENT_PATH, "w") as fh:
            json.dump(doc, fh)

    def _read(self, path):
        with open(path) as fh:
            return json.load(fh)

    def test_market_broadcast_bakes_every_account_then_clears(self):
        self._write_urgent({"seq": 7, "at": "2026-12-02T13:00:03+08:00",
                            "market": True, "accounts": [], "kinds": ["side_policy"]})
        rc, done = self.mod.consume_urgent(["u_a", "u_b"], [], 0, 60)
        self.assertEqual(rc, 0)
        self.assertEqual(done, ["u_a", "u_b"])
        self.assertEqual(self.calls, ["u_a", "u_b"])
        taken = self._read(self.mod.URGENT_TAKEN)
        self.assertEqual(taken["seq"], 7)
        left = self._read(self.mod.URGENT_PATH)
        self.assertFalse(left["market"], "消费完必须把广播位落下（否则每次触发都全烘）")
        self.assertEqual(left["accounts"], [])
        self.assertEqual(left["seq"], 7, "seq 保留：它是幂等键，不允许回落")

    def test_settled_seq_is_not_baked_twice(self):
        # 成功收尾后的形状：market 已落、accounts 已清。此时同 seq 重触发必须直接退
        # （retry timer 每 30 秒打一次，不许每轮重烘一遍）。
        self._write_urgent({"seq": 9, "market": False, "accounts": [],
                            "kinds": ["side_policy"]})
        with open(self.mod.URGENT_TAKEN, "w") as fh:
            json.dump({"seq": 9}, fh)
        rc, done = self.mod.consume_urgent(["u_a"], [], 0, 60)
        self.assertEqual((rc, done), (0, []))
        self.assertEqual(self.calls, [], "已收尾的 seq 不许重复烘焙")

    def test_killed_mid_run_is_retried_on_the_same_seq(self):
        # §URGENT-EDGE 2026-12-04：`taken` 是"先记后做"，进程被 kill（部署/手工停）时它已推进、
        # 脏表却没清。旧判据 `taken.seq >= seq` 会把这条请求永久吞掉（12-04 08:37 现场：
        # taken=4 / 脏表 seq=4，靠 08:45 常规烘焙兜住数据，读面上完全看不出来）。
        self._write_urgent({"seq": 9, "market": True, "accounts": [],
                            "kinds": ["side_policy"]})
        with open(self.mod.URGENT_TAKEN, "w") as fh:
            json.dump({"seq": 9}, fh)
        rc, done = self.mod.consume_urgent(["u_a"], [], 0, 60)
        self.assertEqual(rc, 0)
        self.assertEqual(done, ["u_a"], "被中断的同一 seq 必须重来")
        self.assertEqual(self.calls, ["u_a"])
        left = self._read(self.mod.URGENT_PATH)
        self.assertFalse(left["market"], "重来成功后照常收尾（广播位落下）")
        self.assertEqual(left["seq"], 9, "seq 不回退")

    def test_killed_mid_run_with_accounts_only_is_retried(self):
        # 账号级写法同样要能重来：market=False、accounts 里还留着谁就烘谁。
        self._write_urgent({"seq": 21, "market": False, "accounts": ["u_b"],
                            "kinds": ["risk_list"]})
        with open(self.mod.URGENT_TAKEN, "w") as fh:
            json.dump({"seq": 21}, fh)
        rc, done = self.mod.consume_urgent(["u_a", "u_b"], [], 0, 60)
        self.assertEqual((rc, done), (0, ["u_b"]))
        self.assertEqual(self.calls, ["u_b"])

    def test_account_scoped_only_bakes_named_accounts(self):
        self._write_urgent({"seq": 11, "market": False, "accounts": ["u_b"],
                            "kinds": ["risk_list"]})
        rc, done = self.mod.consume_urgent(["u_a", "u_b", "u_c"], [], 0, 60)
        self.assertEqual(rc, 0)
        self.assertEqual(done, ["u_b"])
        self.assertEqual(self.calls, ["u_b"])

    def test_failure_keeps_the_request_for_the_next_round(self):
        self._write_urgent({"seq": 13, "market": True, "accounts": [], "kinds": ["side_policy"]})
        self.rc = lambda uid: 0 if uid == "u_a" else 2
        rc, _done = self.mod.consume_urgent(["u_a", "u_b"], [], 0, 60)
        self.assertEqual(rc, 1)
        left = self._read(self.mod.URGENT_PATH)
        self.assertTrue(left["market"], "失败必须保留广播位")
        self.assertEqual(left["accounts"], ["u_b"])
        self.assertEqual(left["seq"], 13)
        self.assertFalse(os.path.exists(self.mod.URGENT_TAKEN),
                         "失败时要撤掉 taken，否则下一轮会被幂等键挡住")

    def test_newer_seq_arriving_during_bake_is_preserved(self):
        self._write_urgent({"seq": 15, "market": True, "accounts": [], "kinds": ["side_policy"]})

        def _bake_and_bump(uid, timeout_sec=None, extra_args=None):
            self.calls.append(uid)
            self._write_urgent({"seq": 16, "market": True, "accounts": [],
                                "kinds": ["side_policy"]})
            return 0

        self.mod.bake_one = _bake_and_bump
        rc, _done = self.mod.consume_urgent(["u_a"], [], 0, 60)
        self.assertEqual(rc, 0)
        left = self._read(self.mod.URGENT_PATH)
        self.assertEqual(left["seq"], 16, "烘焙期间的新请求必须保留（否则那次翻转被静默吞掉）")
        self.assertTrue(left["market"])


if __name__ == "__main__":
    unittest.main()