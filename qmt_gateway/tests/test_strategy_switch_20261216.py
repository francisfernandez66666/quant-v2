# -*- coding: utf-8 -*-
"""§7.5 战法开关用户级下发 / 全局参数边界行为锁（2026-12-16）。

覆盖：生产关闭/未移植 derive 拒绝、白名单外 arm 强制 off、账号级空名单缺省对齐 admin、
烘焙侧同式 canonical hash（与 Go internal/server/carrier_dirty.go 同一夹具期望）、
fanout 白名单 admin 回退、publish 成功后落 carrier_effective_hash 并清 pending 标记。
"""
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


def _load_mod(name):
    import importlib.util
    spec = importlib.util.spec_from_file_location(name, name)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


def _load_with_env(path, name, env):
    import importlib.util
    saved_argv = list(sys.argv)
    sys.argv = ["prog"]
    try:
        with mock.patch.dict(os.environ, env, clear=False):
            spec = importlib.util.spec_from_file_location(name, path)
            m = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(m)
            return m
    finally:
        sys.argv = saved_argv


class StrategySwitchRulesTest(unittest.TestCase):
    def setUp(self):
        self.mod = _load_mod("scripts/sync_strategy_switches.py")
        self.snap = json.load(open(os.path.join(GATEWAY, "strategy_switches_snapshot.json"), encoding="utf-8"))
        self.params = json.load(open(os.path.join(GATEWAY, "local_executor_params.json"), encoding="utf-8"))

    def _derive(self, allow=None, arm_patch=None, bad_sid=None):
        snap = json.loads(json.dumps(self.snap))
        params = json.loads(json.dumps(self.params))
        if allow is not None:
            snap["enabled_strategies"] = list(allow)
        if arm_patch:
            params["params"].setdefault("rule_arm", {}).update(arm_patch)
        if bad_sid is not None:
            snap["enabled_strategies"] = list(snap["enabled_strategies"]) + [bad_sid]
        return self.mod.derive(snap, params)

    def test_derive_rejects_production_disabled_and_unmapped(self):
        _b, bad = self._derive(bad_sid="dragon_return")
        self.assertIn("form_disabled_in_production:dragon_return", bad)
        _b, bad = self._derive(bad_sid="momentum")
        self.assertIn("unmapped_form:momentum", bad)

    def test_derive_forces_arm_off_when_out_of_whitelist(self):
        allow = [x for x in self.snap["enabled_strategies"] if x != "n_shape"]
        block, bad = self._derive(allow=allow, arm_patch={"n_shape": "live"})
        self.assertEqual(bad, [])
        self.assertEqual(block["rule_arm"]["n_shape"], "off",
                         "白名单外 arm 必须强制 off（即使旧配置 live/shadow）")
        self.assertEqual(block["rule_arm"]["dragon"], "live",
                         "白名单内 arm 应沿用配置")

    def test_derive_production_closed_always_off(self):
        block, bad = self._derive(arm_patch={"double_bump": "live", "dragon_return": "live"})
        self.assertEqual(bad, [])
        self.assertEqual(block["rule_arm"]["double_bump"], "live")
        self.assertEqual(block["rule_arm"]["dragon_return"], "off")
        self.assertIn("double_bump", block["enabled_strategies"])
        self.assertNotIn("dragon_return", block["enabled_strategies"])
        # double_bump 不在白名单时仍被强制 off（不复用旧 live）
        allow = [x for x in self.snap["enabled_strategies"] if x != "double_bump"]
        block2, bad2 = self._derive(allow=allow,
                                    arm_patch={"double_bump": "live"})
        self.assertEqual(bad2, [])
        self.assertEqual(block2["rule_arm"]["double_bump"], "off")
        self.assertNotIn("double_bump", block2["enabled_strategies"])

    def test_derive_includes_pattern_rules_and_rejects_bad_ones(self):
        # 中文：派生把立即生效的 pattern_rules 写入块，白名单 pat_ 缺规则时拒绝。
        mod = self.mod
        pat = {"id": "pat_7", "name": "p7",
               "conds": [{"factor": "Alpha1", "min": 0, "max": 1},
                         {"factor": "VolShrink"}]}
        snap = json.loads(json.dumps(self.snap))
        params = json.loads(json.dumps(self.params))
        snap["enabled_strategies"] = list(snap["enabled_strategies"]) + ["pat_7"]
        snap["pattern_rules"] = [pat]
        block, bad = mod.derive(snap, params)
        self.assertEqual(bad, [])
        self.assertEqual(block["pattern_rules"], [{
            "id": "pat_7", "name": "pat_7",
            "conds": [{"factor": "Alpha1", "min": 0, "max": 1},
                      {"factor": "VolShrink"}]}])

        # Missing pattern entry for a whitelisted pat_ id.
        snap2 = json.loads(json.dumps(self.snap))
        snap2["enabled_strategies"] = list(snap2["enabled_strategies"]) + ["pat_9"]
        snap2["pattern_rules"] = []
        _b, bad2 = mod.derive(snap2, params)
        self.assertIn("rule_missing:pat_9", bad2)

        # Pattern entry outside the whitelist.
        snap3 = json.loads(json.dumps(self.snap))
        snap3["pattern_rules"] = [pat]
        _b, bad3 = mod.derive(snap3, params)
        self.assertIn("rule_not_allowed:pat_7", bad3)

        # Pattern references an unknown carrier factor.
        snap4 = json.loads(json.dumps(self.snap))
        snap4["enabled_strategies"] = list(snap4["enabled_strategies"]) + ["pat_7"]
        snap4["pattern_rules"] = [{"id": "pat_7",
                                   "conds": [{"factor": "NoSuchFactor"}]}]
        _b, bad4 = mod.derive(snap4, params)
        self.assertIn("factor_def_missing:pat_7:NoSuchFactor", bad4)

        # Malformed / empty conds rejected.
        snap5 = json.loads(json.dumps(self.snap))
        snap5["enabled_strategies"] = list(snap5["enabled_strategies"]) + ["pat_7"]
        snap5["pattern_rules"] = [{"id": "pat_7", "conds": []}]
        _b, bad5 = mod.derive(snap5, params)
        self.assertIn("pattern_conds_empty:pat_7", bad5)
        snap5["pattern_rules"] = [{"id": "pat_7", "conds": [{"min": 1}]}]
        _b, bad6 = mod.derive(snap5, params)
        self.assertIn("pattern_cond_malformed:pat_7", bad6)

    def test_derive_keeps_kind_to_go_four_keys(self):
        block, _bad = self._derive()
        self.assertEqual(sorted(block["strategy_kind_to_go"]),
                         ["double_bump", "dragon", "dragon_return", "n_shape"])


class CarrierHashAndFallbackTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(prefix="sw_hash_")
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        self.carrier = os.path.join(self.dir, "pkg")
        os.makedirs(self.carrier, exist_ok=True)
        self.env = {"QUANT_DATA_DIR": self.dir, "CARRIER_DIR": self.carrier}

    def _write_auth(self, entries):
        cfg = {"configs": [
            {"key": "quant_config_json_v1", "user_id": u, "value": json.dumps(doc, ensure_ascii=True)}
            for u, doc in entries.items()]}
        with open(os.path.join(self.dir, "auth.json"), "w", encoding="utf-8") as fh:
            json.dump(cfg, fh)
        with open(os.path.join(self.dir, "applied_factors.json"), "w", encoding="utf-8") as fh:
            fh.write("[]")

    def test_hash_matches_go_fixture(self):
        mod = _load_with_env(HOTRELOAD, "hr_hash_fix", self.env)
        sub = json.loads('{"qmt":{"strategies":["dragon","n_shape","fac_1"],"mode":"manual","auto_sell":false,"token":"SECRET2","entry_pullback_pct":0.6,"strategy_amounts":{"dragon":10000},"strategy_allocs":{"dragon":20000}},"sizing":{"enabled":false,"max_total_position_pct":0.8},"paper":{"strategies":[]},"strategy":{"chase_max_gap_pct":0.03}}')
        applied = json.loads('[{"id":"fac_1","name":"factor#1","factors":["A","B"],"weights":[1,2],"directions":[1,1],"buy_threshold":0.5},{"id":"fac_2","factors":["A"],"enabled":false}]')
        got = mod.carrier_effective_hash_from(sub, applied, ["dragon", "n_shape", "fac_1"])
        self.assertEqual(got, "0e05ce52655fc43ad9b79d177ce39160b660f5dec05c33c1ff5527fbed8c3f45")

    def test_hash_with_patterns_matches_go_fixture(self):
        mod = _load_with_env(HOTRELOAD, "hr_hash_pat", self.env)
        sub = json.loads('{"qmt":{"strategies":["dragon","n_shape","fac_1","pat_7","pat_8"],"mode":"manual","auto_sell":false,"token":"SECRET2","entry_pullback_pct":0.6,"strategy_amounts":{"dragon":10000},"strategy_allocs":{"dragon":20000}},"sizing":{"enabled":false,"max_total_position_pct":0.8},"paper":{"strategies":[]},"strategy":{"chase_max_gap_pct":0.03}}')
        applied = json.loads('[{"id":"fac_1","name":"factor#1","factors":["A","B"],"weights":[1,2],"directions":[1,1],"buy_threshold":0.5},{"id":"fac_2","factors":["A"],"enabled":false}]')
        patterns = json.loads('[{"id":"pat_7","name":"p7","conds":[{"factor":"A","min":0,"max":1},{"factor":"B"}]},{"id":"pat_8","name":"p8","enabled":false,"conds":[{"factor":"A"}]}]')
        got = mod.carrier_effective_hash_from(
            sub, applied, ["dragon", "n_shape", "fac_1", "pat_7", "pat_8"],
            patterns)
        self.assertEqual(
            got, "ae76c4be5dd034fa478ad7e4c15bb39b77f337f785ef1d87d310323fde8b5552")

    def test_rebuild_snapshots_merges_applied_patterns_and_filters_disabled(self):
        # 中文：热更重建快照合并 applied_patterns，并过滤 enabled=false 的形态规则。
        build = os.path.join(self.dir, "build", "qmt_gateway")
        os.makedirs(build, exist_ok=True)
        with open(os.path.join(build, "strategy_switches_snapshot.json"),
                  "w", encoding="utf-8") as fh:
            fh.write("{}")
        with open(os.path.join(self.dir, "applied_patterns.json"),
                  "w", encoding="utf-8") as fh:
            json.dump([
                {"id": "pat_7", "name": "p7",
                 "conds": [{"factor": "A", "min": 0, "max": 1}]},
                {"id": "pat_8", "name": "p8", "enabled": False,
                 "conds": [{"factor": "A"}]},
            ], fh)
        mod = _load_with_env(HOTRELOAD, "hr_rebuild_pat",
                             dict(self.env, CARRIER_BUILD_DIR=self.dir + "/build"))
        sel, wl_eff = mod.rebuild_snapshots(
            {"qmt": {"strategies": ["dragon", "pat_7", "pat_8"]}},
            [], ["pat_7", "pat_8", "dragon"])
        self.assertEqual(sel, [])
        self.assertEqual(wl_eff, ["pat_7", "dragon"])
        doc = json.load(open(os.path.join(build, "strategy_switches_snapshot.json"),
                             encoding="utf-8"))
        self.assertEqual(doc["enabled_strategies"], ["pat_7", "dragon"])
        self.assertEqual([p["id"] for p in doc["pattern_rules"]], ["pat_7"])

    def test_load_live_empty_whitelist_falls_back_to_admin(self):
        target_doc = {"qmt": {"strategies": [], "enabled": True},
                      "sizing": {"enabled": False}}
        admin_doc = {"qmt": {"strategies": ["dragon", "n_shape"], "enabled": True}}
        self._write_auth({"u_sub": target_doc, ADMIN: admin_doc})
        mod = _load_with_env(HOTRELOAD, "hr_ll_fb", dict(self.env, ACCOUNT_UID="u_sub"))
        qc, rules = mod.load_live()
        self.assertEqual(mod._qmt_strategies_of(qc), ["dragon", "n_shape"])
        self.assertEqual(rules, [])

    def test_fanout_account_whitelist_admin_fallback_and_empty(self):
        target_doc = {"qmt": {"strategies": [], "enabled": True}}
        admin_doc = {"qmt": {"strategies": ["dragon", "n_shape"], "enabled": True}}
        self._write_auth({"u_sub": target_doc, ADMIN: admin_doc})
        mod = _load_with_env(FANOUT, "fn_wl_fb", dict(self.env, QUANT_DATA_DIR=self.dir))
        self.assertEqual(mod._account_whitelist("u_sub"), ["dragon", "n_shape"])
        self.assertEqual(mod._account_whitelist(ADMIN), ["dragon", "n_shape"])
        # 双方都空时返回空表（调用方 FANOUT_WL_MISMATCH 在空集也比对 stage 必须为空）
        self._write_auth({"u_sub": {"qmt": {"strategies": [], "enabled": True}},
                          ADMIN: {"qmt": {"strategies": [], "enabled": True}}})
        mod2 = _load_with_env(FANOUT, "fn_wl_empty", dict(self.env, QUANT_DATA_DIR=self.dir))
        self.assertEqual(mod2._account_whitelist("u_sub"), [])

    def test_publish_carrier_writes_effective_hash_after_publish(self):
        mod = _load_with_env(HOTRELOAD, "hr_pub", dict(self.env, ACCOUNT_UID="u_sub"))
        acct = os.path.join(self.dir, "accounts", "u_sub")
        os.makedirs(acct, exist_ok=True)
        # 模拟 pending 标记（旧）
        with open(os.path.join(acct, "carrier_pending_hash"), "w", encoding="utf-8") as fh:
            fh.write("abc")
        with open(os.path.join(acct, "carrier_pending_direction.json"), "w", encoding="utf-8") as fh:
            fh.write('{"direction":"narrow","hash":"abc"}')
        art = os.path.join(self.dir, "qmt_internal_strategy_v1.py")
        with open(art, "w", encoding="utf-8") as fh:
            fh.write("PARAMS = {}\n")
        mf = mod.publish_carrier(art, "v1-20261216", "sha1", False, effective_hash="abc")
        self.assertEqual(mf["request_state"], "pending")
        with open(os.path.join(acct, "carrier_effective_hash"), encoding="utf-8") as fh:
            self.assertEqual(fh.read().strip(), "abc")
        self.assertFalse(os.path.exists(os.path.join(acct, "carrier_pending_hash")))
        self.assertFalse(os.path.exists(os.path.join(acct, "carrier_pending_direction.json")))


if __name__ == "__main__":
    unittest.main()
