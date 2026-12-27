# -*- coding: utf-8 -*-
"""§FUYAO-STAGE3-BANDS（§435）：条目级 shadow 透传与盒端覆盖断言。"""
import os
import sys
import unittest

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, ROOT)
sys.path.insert(0, os.path.join(ROOT, "..", "scripts"))


class Stage3ShadowOverrideTest(unittest.TestCase):
    def _mod(self):
        import qmt_internal_strategy as mod
        return mod

    # 验证盒端条目级 rule_arm/shadow 覆盖优先级与旧规则无字段时的零值兼容行为。
    def test_override_priority_and_legacy_zero(self):
        mod = self._mod()
        params = {
            "factor_rules": [
                {"id": "fac_1", "shadow": True},
                {"id": "fac_2", "rule_arm": "off"},
                {"id": "fac_3", "rule_arm": "live"},
                {"id": "fac_4"},
            ]
        }
        self.assertEqual(mod._rule_arm_override(params, "fac_1"), "shadow")
        self.assertEqual(mod._rule_arm_override(params, "fac_2"), "off")
        self.assertEqual(mod._rule_arm_override(params, "fac_3"), "live")
        self.assertEqual(mod._rule_arm_override(params, "fac_4"), "")
        self.assertEqual(mod._rule_arm_override(params, "fac_missing"), "")
        self.assertEqual(mod._rule_arm_override(params, ""), "")
        # off 优先于 shadow
        params["factor_rules"][0]["rule_arm"] = "off"
        self.assertEqual(mod._rule_arm_override(params, "fac_1"), "off")

    # §FUYAO-S3-SHADOW-APPROVAL（§436）：shadow 命中只累计影子计数并返回 None（不下单）。
    def test_shadow_signal_only_counts_and_never_orders(self):
        mod = self._mod()
        state = mod._STATE
        saved = {k: state.get(k) for k in
                 ("shadow_hits", "shadow_hits_by_rule", "shadow_hits_cloud")}
        for k in saved:
            state.pop(k, None)
        try:
            summary = {"skipped": []}
            signal = {"kind": "factor_composite", "short_code": "600000.SH",
                      "rule_id": "fac_1", "side": "buy"}
            ret = mod._run_round_signal_precheck(
                signal, "shadow", "600000.SH", {}, "20261227", summary, set(), set())
            self.assertIsNone(ret)
            self.assertEqual(summary["skipped"][-1]["reason"], "rule_shadow")
            self.assertEqual(int(state["shadow_hits"]["n"]), 1)
            self.assertEqual(int(state["shadow_hits_by_rule"][("factor_composite", "fac_1")]["n"]), 1)
            self.assertEqual(int(state["shadow_hits_cloud"]["n"]), 1)
        finally:
            for k, v in saved.items():
                if v is None:
                    state.pop(k, None)
                else:
                    state[k] = v

    # 验证 sync_strategy_switches.derive 透传合法 shadow/rule_arm 并拒绝非法取值。
    def test_derive_passthrough_shadow_rule_arm(self):
        import sync_strategy_switches as sss
        snap = {
            "enabled_strategies": ["fac_1", "fac_2"],
            "factor_rules": [
                {"id": "fac_1", "factors": ["RDRatio"], "weights": {"RDRatio": 1},
                 "directions": {"RDRatio": 1}, "buy_threshold": 70, "shadow": True,
                 "rule_arm": "shadow"},
                {"id": "fac_2", "factors": ["Mom20"], "weights": {"Mom20": 1},
                 "directions": {"Mom20": 1}, "buy_threshold": 70},
            ],
            "pattern_rules": [],
        }
        params_doc = {"params": {"factor_defs": {"RDRatio": {}, "Mom20": {}}}}
        out, errs = sss.derive(snap, params_doc)
        self.assertEqual(errs, [])
        r1, r2 = out["factor_rules"]
        self.assertTrue(r1["shadow"])
        self.assertEqual(r1["rule_arm"], "shadow")
        self.assertNotIn("shadow", r2)
        self.assertNotIn("rule_arm", r2)
        # 非法类型/取值拒绝
        snap["factor_rules"][0]["shadow"] = "yes"
        _, errs = sss.derive(snap, params_doc)
        self.assertTrue(any("rule_shadow_not_bool" in e for e in errs))
        snap["factor_rules"][0]["shadow"] = True
        snap["factor_rules"][0]["rule_arm"] = "bogus"
        _, errs = sss.derive(snap, params_doc)
        self.assertTrue(any("rule_arm_invalid" in e for e in errs))


if __name__ == "__main__":
    unittest.main()
