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
import io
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

    def _write_box_key(self, uid, allocated_at="2026-12-07T10:00:00Z"):
        """§HUANGTAI §3.6：分配记录是唯一准入判据（文件里不含 token）。"""
        acct = os.path.join(self.dir, "accounts", uid)
        os.makedirs(acct, exist_ok=True)
        with open(os.path.join(acct, "box_key.json"), "w") as fh:
            json.dump({"uid": uid, "key_id": "k-" + uid,
                       "allocated_at": allocated_at}, fh)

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
        # §FACAI-BOX-SIGNALS（2026-12-18）：共享 precalc 全账号同源（主仓一份），
        # 朋友账号 staging 也拿到同一份共享文件，不再按账号各存一份。
        self.assertIn("local_executor_precalc.json", staged)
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
            # §FACAI-BOX-SIGNALS：所有账号统一读 accounts/<uid>/carrier_params_runtime.json
            self.assertEqual(json.load(fh)["params"]["keep"], "stale")
        with open(os.path.join(work, "qmt_gateway", "local_executor_precalc.json")) as fh:
            self.assertEqual(json.load(fh)["day"], "20261202",
                             "共享预计算取主仓当日那份，不按账号复制")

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
        # §HUANGTAI §3.6：准入 = enabled + 分配过盒子 key。enabled 单独不够，
        # 环回/心跳也不再是替代判据（见下面两条负锁）。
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
        self._write_box_key("u_on")
        self._write_box_key("u_off")  # 分配过 key 但没开实盘 ⇒ 仍不烘
        self.assertEqual(self.mod.accounts_with_carrier(), ["u_on"])

    def test_accounts_with_carrier_requires_allocated_box_key(self):
        """有 enabled + 非环回网关但**没有** box_key ⇒ 不在清单里（裁决 #7）。"""
        cfg = {"configs": [
            {"key": "quant_config_json_v1", "user_id": "u_nokey",
             "value": json.dumps({"qmt": {"enabled": True,
                                          "gateway_url": "http://10.77.0.2:8789"}})},
        ]}
        with open(self.mod.AUTH, "w") as fh:
            json.dump(cfg, fh)
        self.assertEqual(self.mod.accounts_with_carrier(), [])

    def test_accounts_with_carrier_ignores_heartbeat_without_key(self):
        """负锁：环回 + 新鲜心跳**不再**是准入判据（旧启发式回潮即红）。"""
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
        self.assertEqual(self.mod.accounts_with_carrier(), [])

    def test_accounts_with_carrier_accepts_allocated_box_key(self):
        """分配过 key 的运营账号（环回网关）照常烘焙——判据是 key，不是 host。"""
        cfg = {"configs": [
            {"key": "quant_config_json_v1", "user_id": "u_ops",
             "value": json.dumps({"qmt": {"enabled": True,
                                          "gateway_url": "http://127.0.0.1:8789"}})},
        ]}
        with open(self.mod.AUTH, "w") as fh:
            json.dump(cfg, fh)
        self._write_box_key("u_ops")
        self.assertEqual(self.mod.accounts_with_carrier(), ["u_ops"])

    def test_accounts_with_carrier_rejects_expired_box_key(self):
        """过期的分配记录按未分配处理。"""
        cfg = {"configs": [
            {"key": "quant_config_json_v1", "user_id": "u_exp",
             "value": json.dumps({"qmt": {"enabled": True,
                                          "gateway_url": "http://10.77.0.2:8789"}})},
        ]}
        with open(self.mod.AUTH, "w") as fh:
            json.dump(cfg, fh)
        acct = os.path.join(self.dir, "accounts", "u_exp")
        os.makedirs(acct, exist_ok=True)
        with open(os.path.join(acct, "box_key.json"), "w") as fh:
            json.dump({"uid": "u_exp", "key_id": "k", "allocated_at": "2026-01-01T00:00:00Z",
                       "expires_at": "2026-06-01T00:00:00Z"}, fh)
        self.assertEqual(self.mod.accounts_with_carrier(), [])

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


class CarrierHeldCodesTest(unittest.TestCase):
    """§URGENT-EDGE 第二半（2026-12-04）：`extract_held_codes()` 必须真的读到持仓。

    事故形态（**静默失效**）：函数里写的是 `SELECT DISTINCT code FROM real_positions`，而
    `real_positions` 的真实列是 **`ts_code`**（形如 `600580.SH`）⇒ SQLite 每次抛
    `no such column: code` ⇒ 被 fail-open 分支吞成一行 `HOTRELOAD_HELD_FALLBACK` ⇒
    `force_sell = neg_all & held` 恒空（新闻闸的"负分持仓强制卖出"整条腿从未生效），
    而 fan-out 只回传子进程最后 8 行，那行读数根本进不了 journal ⇒ 读面上与"今天没有负分持仓"
    完全同形。所以这里的判据是**用生产 schema 真读一次**，不是断言源码里有个字符串。
    """

    def setUp(self):
        self.dir = tempfile.mkdtemp(prefix="mt_held_")
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        self.db = os.path.join(self.dir, "trading.db")
        self.mod = _load(HOTRELOAD, "hr_held_under_test", env=dict(os.environ))
        self.mod.HOTRELOAD_DB = self.db

    def _mk(self, rows, columns=("ts_code", "qty", "user_id")):
        """按给定列建 `real_positions` 并插行（列名可换成错的那一版做负锁）。

        `qty` 声明成 INTEGER 与生产一致——全声明 TEXT 时 SQLite 的类型亲和会让 `'0' > 0`
        成立，`qty=0` 的僵尸行就会混进来（那样测的就不是真 schema 了）。
        """
        import sqlite3
        conn = sqlite3.connect(self.db)
        try:
            conn.execute("CREATE TABLE real_positions (%s)" % ", ".join(
                "%s %s" % (c, "INTEGER" if c == "qty" else "TEXT") for c in columns))
            conn.executemany(
                "INSERT INTO real_positions (%s) VALUES (%s)" % (
                    ", ".join(columns), ", ".join("?" * len(columns))), rows)
            conn.commit()
        finally:
            conn.close()

    def _run(self):
        buf = io.StringIO()
        with mock.patch("sys.stdout", buf):
            out = self.mod.extract_held_codes()
        return out, buf.getvalue()

    def test_reads_ts_code_with_suffix_stripped(self):
        self._mk([("600580.SH", 3800, ADMIN), ("000001.SZ", 100, ADMIN)])
        out, text = self._run()
        self.assertEqual(out, {"600580", "000001"})
        self.assertIn("HOTRELOAD_HELD n=2", text, "成功也要有正读数，否则 n=0 与腿没跑分不开")
        self.assertNotIn("HOTRELOAD_HELD_FALLBACK", text)

    def test_legacy_global_rows_count_as_this_account(self):
        # 归属口径对齐 Go `store.RealPositionsForUser`：`user_id=''` 的遗留全局行属于本账号。
        self._mk([("600519.SH", 200, ""), ("600036.SH", 300, ADMIN)])
        out, _ = self._run()
        self.assertEqual(out, {"600519", "600036"})

    def test_other_account_and_zero_qty_are_excluded(self):
        self._mk([("600580.SH", 3800, ADMIN), ("600580.SH", 900, "u_friend"),
                  ("000002.SZ", 0, ADMIN)])
        out, _ = self._run()
        self.assertEqual(out, {"600580"}, "别的账号持仓与 qty=0 的僵尸行都不许进 force_sell")

    def test_wrong_column_fails_open_with_explicit_readout(self):
        # 负锁：真要再退回 `code` 列，这里是"空表 + 一行 FALLBACK"，不许静默变成"没持仓"。
        self._mk([("600580.SH", 3800, ADMIN)], columns=("code", "qty", "user_id"))
        out, text = self._run()
        self.assertEqual(out, set(), "读不到就退化成空表（fail-open，不下猛药）")
        self.assertIn("HOTRELOAD_HELD_FALLBACK", text)

    def test_missing_db_is_fail_open(self):
        self.mod.HOTRELOAD_DB = os.path.join(self.dir, "nope.db")
        out, text = self._run()
        self.assertEqual(out, set())
        self.assertIn("HOTRELOAD_HELD_FALLBACK", text)

    def test_force_sell_uses_real_holdings(self):
        """接线锁：`held` 必须真的进 `force_sell = neg_all & held`（腿在但没接＝等于没做）。"""
        # §TZ-RACE-CI：中国墙钟固定 UTC+8，不依赖宿主机本地时区。
        today = datetime.datetime.now(
            datetime.timezone(datetime.timedelta(hours=8))).strftime("%Y-%m-%d")
        gate = os.path.join(self.dir, "news_gate_today.json")
        with open(gate, "w") as fh:
            json.dump({"day": today, "negative_codes": {"600580": -12, "000002": -8},
                       "positive_codes": {}}, fh)
        self.mod.NEWS_GATE_TODAY = gate
        self.mod.extract_held_codes = lambda: {"600580", "600036"}
        out = self.mod.extract_news_gate()
        self.assertEqual(out["force_sell"], ["600580"],
                         "负分且**持有**的票才进 force_sell；未持有的负分票留在 negative")


class CarrierAccountLockTest(unittest.TestCase):
    """Overlapping regular hotreload and urgent side-policy on one account must
    not rebuild the staging tree mid-bake and must not report rc=75 as failure."""

    def test_fanout_skips_busy_account_without_rebuilding_stage(self):
        # 中文：账号锁被占用时 fanout 直接跳过，不重建 staging，也不把 rc=75 当失败。
        import fcntl
        d = tempfile.mkdtemp(prefix="mt_lock_")
        self.addCleanup(shutil.rmtree, d, ignore_errors=True)
        mod = _load(FANOUT, "fanout_lock_under_test", env={"QUANT_DATA_DIR": d})
        lock = open(os.path.join(d, "carrier_hotreload_u_x.lock"), "a+")
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            calls = []
            mod.rebuild_stage = lambda uid: calls.append(uid) or d
            buf = io.StringIO()
            with mock.patch("sys.stdout", buf), \
                    mock.patch.object(mod.subprocess, "run") as run:
                rc = mod.bake_one("u_x", 60, [])
        finally:
            lock.close()
        self.assertEqual(rc, 0)
        self.assertFalse(run.called)
        self.assertEqual(calls, [])
        self.assertIn("FANOUT_ACCOUNT_BUSY uid=u_x", buf.getvalue())

    def test_fanout_holds_account_lock_and_child_skips_relock(self):
        d = tempfile.mkdtemp(prefix="mt_lock2_")
        self.addCleanup(shutil.rmtree, d, ignore_errors=True)
        os.makedirs(os.path.join(d, "qmt_gateway"))
        mod = _load(FANOUT, "fanout_lock2_under_test", env={"QUANT_DATA_DIR": d})
        work = tempfile.mkdtemp(prefix="mt_lock2_work_")
        self.addCleanup(shutil.rmtree, work, ignore_errors=True)
        mod.rebuild_stage = lambda uid: work
        mod.persist_account_state = lambda uid, w: None
        mod._account_whitelist = lambda uid: []
        seen = {}

        def fake_run(cmd, env=None, **kw):
            seen["env"] = dict(env or {})
            return mock.Mock(returncode=0, stdout="ok", stderr="")

        with mock.patch.object(mod.subprocess, "run", side_effect=fake_run):
            self.assertEqual(mod.bake_one("u_x", 60, []), 0)
        self.assertEqual(seen["env"].get("CARRIER_ACCOUNT_LOCK_HELD"), "1")

    def test_hotreload_main_skips_lock_when_fanout_holds_it(self):
        d = tempfile.mkdtemp(prefix="mt_lock3_")
        self.addCleanup(shutil.rmtree, d, ignore_errors=True)
        mod = _load(HOTRELOAD, "hr_lock_under_test",
                    argv=["--account-uid", "u_x"],
                    env={"QUANT_DATA_DIR": d})
        mod.box_key_allocated = lambda uid, data_dir: True
        with mock.patch.dict(os.environ, {"CARRIER_ACCOUNT_LOCK_HELD": "1"}), \
                mock.patch.object(mod, "_main_impl", return_value=0) as impl:
            self.assertEqual(mod.main(), 0)
        self.assertTrue(impl.called)


class CarrierGlobalLockTest(unittest.TestCase):
    """Global non-blocking flock between regular and urgent fanout + shared bake rc=75."""

    def _load_mod(self, tag):
        d = tempfile.mkdtemp(prefix="mt_glock_")
        self.addCleanup(shutil.rmtree, d, ignore_errors=True)
        mod = _load(FANOUT, "fanout_glock_%s" % tag, env={"QUANT_DATA_DIR": d})
        return d, mod

    @staticmethod
    def _run_main(mod, argv):
        buf = io.StringIO()
        with mock.patch.object(sys, "argv", ["prog"] + list(argv)), \
                mock.patch("sys.stdout", buf):
            rc = mod.main()
        return rc, buf.getvalue()

    # 全局锁被占：常规 fanout 打 busy 退 0，共享烘焙/账号循环一律不跑
    def test_global_lock_busy_returns_zero_without_running_work(self):
        import fcntl
        d, mod = self._load_mod("busy")
        mod.accounts_with_carrier = lambda: ["u_a"]
        shared = mock.Mock(return_value=0)
        bake = mock.Mock(return_value=0)
        urgent = mock.Mock(return_value=(0, []))
        mod.bake_shared_once = shared
        mod.bake_one = bake
        mod.consume_urgent = urgent
        lock = open(os.path.join(d, "carrier_fanout_global.lock"), "a+")
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            rc, out = self._run_main(mod, [])
        finally:
            lock.close()
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_GLOBAL_BUSY reason=global_locked", out)
        self.assertFalse(shared.called)
        self.assertFalse(bake.called)
        self.assertFalse(urgent.called)

    # 全局锁被占：--urgent 同样打 busy 退 0，不消费 urgent 队列
    def test_urgent_busy_skips_consume_urgent_and_returns_zero(self):
        import fcntl
        d, mod = self._load_mod("busy_urgent")
        mod.accounts_with_carrier = lambda: ["u_a"]
        with open(os.path.join(d, "carrier_urgent.json"), "w") as fh:
            json.dump({"seq": 1, "market": True, "accounts": [], "kinds": ["side_policy"]}, fh)
        shared = mock.Mock(return_value=0)
        urgent = mock.Mock(return_value=(0, ["u_a"]))
        mod.bake_shared_once = shared
        mod.consume_urgent = urgent
        lock = open(os.path.join(d, "carrier_fanout_global.lock"), "a+")
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            rc, out = self._run_main(mod, ["--urgent"])
        finally:
            lock.close()
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_GLOBAL_BUSY reason=global_locked", out)
        self.assertFalse(shared.called)
        self.assertFalse(urgent.called)

    # 无 seq 的 urgent 直接跳过，不得取锁/共享烘焙/消费。
    def test_urgent_idle_no_seq_skips_lock_shared_bake_and_consume(self):
        d, mod = self._load_mod("urgent_idle")
        mod.accounts_with_carrier = lambda: ["u_a"]
        mod.acquire_global_lock = mock.Mock(return_value=("locked", object()))
        mod.release_global_lock = mock.Mock()
        mod.bake_shared_once = mock.Mock(return_value=0)
        mod.consume_urgent = mock.Mock(return_value=(0, []))
        rc, out = self._run_main(mod, ["--urgent"])
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_URGENT idle reason=no_seq", out)
        self.assertIn("FANOUT_RESULT OK urgent=1", out)
        self.assertFalse(mod.acquire_global_lock.called)
        self.assertFalse(mod.release_global_lock.called)
        self.assertFalse(mod.bake_shared_once.called)
        self.assertFalse(mod.consume_urgent.called)

    # 已消费的 urgent 不应再取锁/共享烘焙/消费（幂等早退）。
    def test_urgent_settled_skips_lock_shared_bake_and_consume(self):
        d, mod = self._load_mod("urgent_settled")
        mod.accounts_with_carrier = lambda: ["u_a"]
        with open(os.path.join(d, "carrier_urgent.json"), "w") as fh:
            json.dump({"seq": 80, "accounts": [], "market": False}, fh)
        with open(os.path.join(d, "carrier_urgent.taken.json"), "w") as fh:
            json.dump({"seq": 80, "market": True}, fh)
        mod.acquire_global_lock = mock.Mock(return_value=("locked", object()))
        mod.release_global_lock = mock.Mock()
        mod.bake_shared_once = mock.Mock(return_value=0)
        mod.consume_urgent = mock.Mock(return_value=(0, []))
        rc, out = self._run_main(mod, ["--urgent"])
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_URGENT skip reason=already_taken taken_seq=80 seq=80", out)
        self.assertIn("FANOUT_RESULT OK urgent=1", out)
        self.assertFalse(mod.acquire_global_lock.called)
        self.assertFalse(mod.release_global_lock.called)
        self.assertFalse(mod.bake_shared_once.called)
        self.assertFalse(mod.consume_urgent.called)

    # pending 的 urgent 必须按 取锁→共享烘焙→消费→释放 顺序执行。
    def test_urgent_pending_still_locks_bakes_shared_then_consumes(self):
        d, mod = self._load_mod("urgent_pending")
        mod.accounts_with_carrier = lambda: ["u_a"]
        with open(os.path.join(d, "carrier_urgent.json"), "w") as fh:
            json.dump({"seq": 82, "market": True, "accounts": []}, fh)
        order = []
        fake_fh = object()
        mod.acquire_global_lock = mock.Mock(side_effect=lambda: (order.append("acquire") or ("locked", fake_fh)))
        mod.release_global_lock = mock.Mock(side_effect=lambda fh: order.append(("release", fh)))
        mod.bake_shared_once = mock.Mock(side_effect=lambda timeout_sec=0: (order.append("shared") or 0))
        mod.consume_urgent = mock.Mock(side_effect=lambda *a: (order.append("consume") or (0, [])))
        rc, out = self._run_main(mod, ["--urgent"])
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_RESULT OK urgent=1", out)
        self.assertEqual(order[0], "acquire")
        self.assertEqual(order[1], "shared")
        self.assertEqual(order[2], "consume")
        self.assertEqual(order[3], ("release", fake_fh))

    # 同 seq 续跑仍应按账号消费一次。
    def test_urgent_resume_same_seq_pending_still_runs(self):
        d, mod = self._load_mod("urgent_resume")
        mod.accounts_with_carrier = lambda: ["u_a"]
        with open(os.path.join(d, "carrier_urgent.json"), "w") as fh:
            json.dump({"seq": 81, "market": True, "accounts": []}, fh)
        with open(os.path.join(d, "carrier_urgent.taken.json"), "w") as fh:
            json.dump({"seq": 81, "accounts": ["u_a"]}, fh)
        fake_fh = object()
        mod.acquire_global_lock = mock.Mock(return_value=("locked", fake_fh))
        mod.release_global_lock = mock.Mock()
        mod.bake_shared_once = mock.Mock(return_value=0)
        mod.bake_one = mock.Mock(return_value=0)
        rc, out = self._run_main(mod, ["--urgent"])
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_URGENT resume seq=81", out)
        self.assertIn("FANOUT_RESULT OK urgent=1", out)
        self.assertEqual(mod.bake_one.call_count, 1)
        self.assertEqual(mod.bake_one.call_args[0][0], "u_a")

    # 取锁后复核发现已消费须跳过共享烘焙与消费。
    def test_urgent_settled_before_lock_recheck_skips_shared_bake(self):
        d, mod = self._load_mod("urgent_recheck")
        mod.accounts_with_carrier = lambda: ["u_a"]
        with open(os.path.join(d, "carrier_urgent.json"), "w") as fh:
            json.dump({"seq": 90, "market": True, "accounts": []}, fh)
        fake_fh = object()
        def fake_acquire():
            with open(os.path.join(d, "carrier_urgent.taken.json"), "w") as fh:
                json.dump({"seq": 90}, fh)
            with open(os.path.join(d, "carrier_urgent.json"), "w") as fh:
                json.dump({"seq": 90, "market": False, "accounts": []}, fh)
            return "locked", fake_fh
        mod.acquire_global_lock = mock.Mock(side_effect=fake_acquire)
        mod.release_global_lock = mock.Mock()
        mod.bake_shared_once = mock.Mock(return_value=0)
        mod.consume_urgent = mock.Mock(return_value=(0, []))
        rc, out = self._run_main(mod, ["--urgent"])
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_URGENT skip reason=already_taken taken_seq=90 seq=90", out)
        self.assertFalse(mod.bake_shared_once.called)
        self.assertFalse(mod.consume_urgent.called)
        mod.release_global_lock.assert_called_once_with(fake_fh)

    # 非 urgent 入口不受已消费 urgent 表影响。
    def test_non_urgent_run_unaffected_by_settled_urgent_table(self):
        d, mod = self._load_mod("non_urgent")
        mod.accounts_with_carrier = lambda: ["u_a"]
        with open(os.path.join(d, "carrier_urgent.json"), "w") as fh:
            json.dump({"seq": 80, "accounts": [], "market": False}, fh)
        with open(os.path.join(d, "carrier_urgent.taken.json"), "w") as fh:
            json.dump({"seq": 80, "market": True}, fh)
        mod.acquire_global_lock = mock.Mock(return_value=("locked", object()))
        mod.release_global_lock = mock.Mock()
        mod.bake_shared_once = mock.Mock(return_value=0)
        mod.bake_one = mock.Mock(return_value=0)
        rc, out = self._run_main(mod, [])
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_RESULT OK accounts=1", out)
        self.assertTrue(mod.bake_shared_once.called)
        self.assertTrue(mod.bake_one.called)

    def test_global_lock_released_after_run(self):
        import fcntl
        d, mod = self._load_mod("release")
        mod.accounts_with_carrier = lambda: ["u_a"]
        mod.bake_shared_once = mock.Mock(return_value=0)
        mod.bake_one = mock.Mock(return_value=0)
        rc, out = self._run_main(mod, [])
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_RESULT OK accounts=1", out)
        probe = open(os.path.join(d, "carrier_fanout_global.lock"), "a+")
        try:
            fcntl.flock(probe, fcntl.LOCK_EX | fcntl.LOCK_NB)
        finally:
            probe.close()

    # 共享烘焙真失败 die 退出后全局锁仍释放（finally 兜底）
    def test_global_lock_released_after_die(self):
        import fcntl
        d, mod = self._load_mod("release_die")
        mod.accounts_with_carrier = lambda: ["u_a"]
        mod.bake_shared_once = mock.Mock(return_value=1)
        buf = io.StringIO()
        with mock.patch.object(sys, "argv", ["prog"]), mock.patch("sys.stdout", buf):
            with self.assertRaises(SystemExit) as cm:
                mod.main()
        self.assertEqual(cm.exception.code, 2)
        self.assertIn("FANOUT_ABORT reason=shared_bake_failed:rc=1", buf.getvalue())
        probe = open(os.path.join(d, "carrier_fanout_global.lock"), "a+")
        try:
            fcntl.flock(probe, fcntl.LOCK_EX | fcntl.LOCK_NB)
        finally:
            probe.close()

    def test_dry_run_bypasses_busy_global_lock(self):
        import fcntl
        d, mod = self._load_mod("dryrun")
        mod.accounts_with_carrier = lambda: ["u_a"]
        mod.stage_dir = lambda uid: os.path.join(d, "stage", uid)
        lock = open(os.path.join(d, "carrier_fanout_global.lock"), "a+")
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            rc, out = self._run_main(mod, ["--dry-run"])
        finally:
            lock.close()
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_RESULT dry_run=1 accounts=1", out)
        self.assertNotIn("FANOUT_GLOBAL_BUSY", out)

    # --publish-only 不取全局锁（受账号锁+发布锁保护，无 timer 重试）
    def test_publish_only_bypasses_global_lock(self):
        import fcntl
        d, mod = self._load_mod("publish_only")
        mod.accounts_with_carrier = lambda: ["u_a"]
        mod.publish_one = mock.Mock(return_value=0)
        lock = open(os.path.join(d, "carrier_fanout_global.lock"), "a+")
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            rc, out = self._run_main(mod, ["--publish-only"])
        finally:
            lock.close()
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_PUBLISH_DONE accounts=1 failed=0", out)
        self.assertNotIn("FANOUT_GLOBAL_BUSY", out)
        self.assertTrue(mod.publish_one.called)

    def test_shared_bake_rc75_is_benign_busy(self):
        d, mod = self._load_mod("shared75")
        mod.accounts_with_carrier = lambda: ["u_a"]
        mod.bake_shared_once = mock.Mock(return_value=75)
        mod.bake_one = mock.Mock(return_value=0)
        rc, out = self._run_main(mod, [])
        self.assertEqual(rc, 0)
        self.assertIn("FANOUT_SHARED_BUSY reason=lock_busy", out)
        self.assertNotIn("FANOUT_ABORT", out)
        self.assertFalse(mod.bake_one.called)

    def test_shared_bake_real_failure_still_aborts(self):
        d, mod = self._load_mod("sharedfail")
        mod.accounts_with_carrier = lambda: ["u_a"]
        mod.bake_shared_once = mock.Mock(return_value=1)
        buf = io.StringIO()
        with mock.patch.object(sys, "argv", ["prog"]), mock.patch("sys.stdout", buf):
            with self.assertRaises(SystemExit) as cm:
                mod.main()
        self.assertEqual(cm.exception.code, 2)
        self.assertIn("FANOUT_ABORT reason=shared_bake_failed:rc=1", buf.getvalue())
        self.assertNotIn("FANOUT_SHARED_BUSY", buf.getvalue())

    def test_shared_bake_timeout_still_fails_fast(self):
        d, mod = self._load_mod("sharedtimeout")

        def fake_run(*args, **kwargs):
            raise mod.subprocess.TimeoutExpired(["x"], 120)

        buf = io.StringIO()
        with mock.patch.object(mod.subprocess, "run", side_effect=fake_run), \
                mock.patch("sys.stdout", buf):
            rc = mod.bake_shared_once(timeout_sec=120)
        self.assertEqual(rc, 1)
        self.assertIn("FANOUT_SHARED_BAKE_TIMEOUT", buf.getvalue())


class CarrierCritRelayTest(unittest.TestCase):
    """fan-out 的子进程读数转发：关键腿读数**不许被 tail-8 截掉**。

    事故形态：`extract_held_codes()` 的 `HOTRELOAD_HELD_FALLBACK` 在烘焙器的**第 3 行**，
    而这里只回传最后 8 行 ⇒ journal 里永远看不到它。每条腿静默失效时，"没读数"与"没数据"
    在读面上同形，所以 CRIT 前缀必须**无条件**转发（按类限量防刷屏）。
    """

    def setUp(self):
        self.mod = _load(FANOUT, "fanout_relay_under_test")

    def _relay(self, text):
        buf = io.StringIO()
        with mock.patch("sys.stdout", buf):
            self.mod.relay_critical("u_x", text)
        return buf.getvalue()

    def test_early_line_beyond_tail_window_is_forwarded(self):
        early = "HOTRELOAD_HELD_FALLBACK OperationalError('no such column: code')"
        body = "\n".join([early] + ["noise %d" % i for i in range(30)])
        out = self._relay(body)
        self.assertIn("HOTRELOAD_HELD_FALLBACK", out,
                      "关键腿读数必须能进 journal，否则静默失效与没数据同形")
        self.assertIn("[u_x]", out)

    def test_all_declared_prefixes_are_forwarded(self):
        out = self._relay("HOTRELOAD_HELD n=2 codes=600580\n"
                          "HOTRELOAD_NEWS_GATE neg=1 sector_neg=0 pos=24 force_sell=1 reversal=0\n"
                          "HOTRELOAD_TP_PLAN n=5 manual=0 unknown_tp=0 day=20261204\n"
                          "PREGEN_BLAST_STALE limit_day=20261117 blast_day=20261117\n"
                          "HOTRELOAD_SECTOR_OBS day=20261208 rows=34 thresholds={}\n"
                          "HOTRELOAD_SECTOR_MAP_JOIN mapped=5546 boards=37 hit=4455\n"
                          # §PARAMS-AUDIT（2026-12-11）：烘参逐键 diff 读数也进了 CRIT_PREFIXES，
                          # 本用例是"声明了就必须真转发"的闭环锁，夹具必须跟着补一行——
                          # 漏补时红的是这条用例而不是转发表，正好逼出"加了前缀没补夹具"。
                          "HOTRELOAD_PARAMS_DIFF version=v9-20261211 changed=1 added=0 removed=0\n"
                          "HOTRELOAD_PARAMS_SNAPSHOT keep=12 versions=3 pruned=0 freed_bytes=0\n"
                          # §WL-SELFCHECK（2026-12-16）：白名单产物自检读数也必须越过 tail-8。
                          "HOTRELOAD_WL_SELFCHECK n=49 db=0 sha=0cd517c9fcf3\n"
                          "HOTRELOAD_SHARED_PRECAL_STALE reason=coverage\n"
                          "HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE day=20261229\n"
                          "HOTRELOAD_SHARED_MINUTE_BARS_NEED_STALE day=20261229\n"
                          "HOTRELOAD_SHARED_SECTOR_MAP_STALE day=20261229\n"
                          "HOTRELOAD_SHARED_SECTOR_STALE day=20261229\n"
                          "HOTRELOAD_SHARED_FLOW_STALE day=20261229\n"
                          "HOTRELOAD_SHARED_VWAP_CURVES_STALE day=20261229\n"
                          "HOTRELOAD_SHARED_BUCKETS_STALE day=20261229\n"
                          "HOTRELOAD_SHARED_TMACRO_FALLBACK_STALE day=20261229\n"
                          "HOTRELOAD_SHARED_STALE reason=old\n"
                          "HOTRELOAD_PRECALC_STALE day=20261229\n"
                          "HOTRELOAD_PRECAL_ENSURE_FAIL reason=x\n"
                          "unrelated line\n")
        for pfx in self.mod.CRIT_PREFIXES:
            self.assertIn(pfx, out, "声明的前缀必须真的被转发（%s）" % pfx)
        self.assertNotIn("unrelated line", out, "非关键行不许借这条通道刷屏")

    def test_per_prefix_cap_prevents_flood(self):
        body = "\n".join("HOTRELOAD_HELD n=%d" % i for i in range(20))
        out = self._relay(body)
        self.assertEqual(out.count("HOTRELOAD_HELD"), self.mod.CRIT_PER_PREFIX)

    def test_prefix_matching_is_not_a_loose_substring(self):
        # 负锁：只认行首前缀（`XHOTRELOAD_HELD` 或日志正文里提到它都不算）。
        out = self._relay("XHOTRELOAD_HELD n=1\nsee HOTRELOAD_HELD for details\n")
        self.assertEqual(out.strip(), "")

    def test_bake_one_actually_calls_the_relay(self):
        """接线锁：`relay_critical` 存在但没被 `bake_one` 调用，等于这条腿没接上。

        事故形态是"读数在，但落在 tail-8 之外"——所以这里必须让关键行出现在**第 1 行**、
        后面跟 30 行噪音，再断言它进了 stdout（真走 `bake_one` 的那条路）。
        """
        work = tempfile.mkdtemp(prefix="mt_relay_work_")
        self.addCleanup(shutil.rmtree, work, ignore_errors=True)
        self.mod.rebuild_stage = lambda uid: work
        self.mod.persist_account_state = lambda uid, w: None
        early = "HOTRELOAD_HELD n=2 codes=600580"
        body = "\n".join([early] + ["filler %d" % i for i in range(30)])
        # §TEST-ISOLATION（2026-12-06 UAT 复核顺手修）：这里必须用 mock.patch.object 而**不能**
        # 直接给 `self.mod.subprocess.run` 赋值——热更模块里的 `subprocess` 就是全局模块对象，
        # 直接赋值等于把整个测试进程的 subprocess.run 永久换成 Mock，之后所有跑构建器/CLI 的
        # 用例（replay / close_gate / friend_package / local_executor / wiring…）都会拿到空
        # stdout 而假红（实测全量 pytest 32 failed / 274 errors，单文件跑全绿就是这个原因）。
        # English: patch the shared subprocess.run only inside the with-block so it is restored.
        with mock.patch.object(self.mod.subprocess, "run", mock.Mock(
                return_value=mock.Mock(returncode=0, stdout=body, stderr=""))):
            buf = io.StringIO()
            with mock.patch("sys.stdout", buf):
                rc = self.mod.bake_one("u_x", 60, [])
        self.assertEqual(rc, 0)
        self.assertIn(early, buf.getvalue(),
                      "关键腿读数必须在 bake_one 里被转发（否则 tail-8 把它吃掉）")


    def test_bake_shared_once_relays_early_critical_lines(self):
        early = "HOTRELOAD_SHARED_PRECAL_STALE reason=coverage"
        tail = ["tail-0", "tail-1", "tail-2", "tail-3"]
        body = "\n".join([early] + ["noise %d" % i for i in range(30)] + tail)
        with mock.patch.object(self.mod.subprocess, "run", mock.Mock(
                return_value=mock.Mock(returncode=0, stdout=body, stderr=""))):
            buf = io.StringIO()
            with mock.patch("sys.stdout", buf):
                rc = self.mod.bake_shared_once(timeout_sec=10)
        out = buf.getvalue()
        self.assertEqual(rc, 0)
        self.assertIn("[shared] ! HOTRELOAD_SHARED_PRECAL_STALE", out)
        self.assertIn("[shared] tail-3", out)
        self.assertIn("[shared] tail-0", out)

    # 共享烘焙只在 tail 转发前缀进 CRIT_PREFIXES，不追加 OK 行。
    def test_bake_shared_once_relays_shared_stale_prefixes(self):
        prefixes = [
            "HOTRELOAD_SHARED_PRECAL_STALE",
            "HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE",
            "HOTRELOAD_SHARED_MINUTE_BARS_NEED_STALE",
            "HOTRELOAD_SHARED_SECTOR_MAP_STALE",
            "HOTRELOAD_SHARED_SECTOR_STALE",
            "HOTRELOAD_SHARED_FLOW_STALE",
            "HOTRELOAD_SHARED_VWAP_CURVES_STALE",
            "HOTRELOAD_SHARED_BUCKETS_STALE",
            "HOTRELOAD_SHARED_TMACRO_FALLBACK_STALE",
            "HOTRELOAD_SHARED_STALE",
            "HOTRELOAD_PRECALC_STALE",
            "HOTRELOAD_PRECAL_ENSURE_FAIL",
        ]
        body = "\n".join("%s x=1" % p for p in prefixes)
        buf = io.StringIO()
        with mock.patch("sys.stdout", buf):
            self.mod.relay_critical("shared", body)
        out = buf.getvalue()
        for pfx in prefixes:
            self.assertIn("[shared] ! %s" % pfx, out)
        for ok_line in ("HOTRELOAD_SHARED_OK x=1",
                        "HOTRELOAD_PRECAL_ENSURE_OK x=1",
                        "HOTRELOAD_SHARED_RISKLIST x=1"):
            buf2 = io.StringIO()
            with mock.patch("sys.stdout", buf2):
                self.mod.relay_critical("shared", ok_line)
            self.assertEqual(buf2.getvalue().strip(), "")

    def test_shared_relay_is_not_a_loose_substring(self):
        buf = io.StringIO()
        with mock.patch("sys.stdout", buf):
            self.mod.relay_critical("shared",
                "xHOTRELOAD_SHARED_PRECAL_STALE x=1\nsee HOTRELOAD_SHARED_PRECAL_STALE x=1\n")
        self.assertEqual(buf.getvalue().strip(), "")

if __name__ == "__main__":
    unittest.main()