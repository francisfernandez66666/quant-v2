# test_n_shape_live_20261218.py — §NSHAPE-LIVE（2026-12-18）行为锁。
#
# n_shape 全链路 shadow -> live：4 处代码（JSON / baked PARAMS / 热更基表 /
# Go carrierBaseRuleArm）一致；pattern_template 仍 shadow、dragon_return 仍
# off（不得顺手放宽；double_bump 2026-12-21 owner 裁决重开 live）；两处
# golden hash 同步为新值。
import json
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, GATEWAY)

import local_executor as lex  # noqa: E402

NEW_HASH = "0e05ce52655fc43ad9b79d177ce39160b660f5dec05c33c1ff5527fbed8c3f45"
OLD_HASH = "4fc6a3664a2974fb3a6d18d2e14bf7f65b1b7088b437f8b4414432fb3afff048"


class NShapeLiveTest(unittest.TestCase):
    def test_json_and_baked_rule_arm_agree(self):
        with open(os.path.join(GATEWAY, "local_executor_params.json"),
                  encoding="utf-8") as fh:
            arm = json.load(fh)["params"]["rule_arm"]
        self.assertEqual(arm.get("n_shape"), "live")
        self.assertEqual(arm.get("pattern_template"), "shadow")
        self.assertEqual(arm.get("double_bump"), "live")
        self.assertEqual(arm.get("dragon_return"), "off")
        self.assertEqual(lex.PARAMS["rule_arm"], arm)

    def test_hot_reload_and_go_base_rule_arm(self):
        # 中文：热更基表与 Go carrierBaseRuleArm 的 n_shape 同步 live。
        with open(os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py"),
                  encoding="utf-8") as fh:
            py = fh.read()
        self.assertIn('"n_shape": "live"', py)
        start = py.index("CARRIER_BASE_RULE_ARM = {")
        block = py[start:py.index("}", start)]
        self.assertNotIn('"n_shape": "shadow"', block)
        self.assertIn('"pattern_template": "shadow"', block)
        # 中文：carrierBaseRuleArm 已收敛到 internal/carrier，读取新旧两处拼接以兼容迁移。
        with open(os.path.join(REPO, "internal", "server", "carrier_dirty.go"),
                  encoding="utf-8") as fh:
            go = fh.read()
        with open(os.path.join(REPO, "internal", "carrier", "dirty.go"),
                  encoding="utf-8") as fh:
            go += "\n" + fh.read()
        start = go.index("var carrierBaseRuleArm = map[string]string{")
        block = go[start:go.index("}", start)]
        self.assertIn('"n_shape":          "live"', block)
        self.assertNotIn('"n_shape":          "shadow"', block)

    def test_golden_hashes_updated_everywhere(self):
        files = [
            os.path.join(HERE, "test_strategy_switch_20261216.py"),
            os.path.join(REPO, "internal", "server",
                         "carrier_dirty_20261216_test.go"),
        ]
        for path in files:
            with open(path, encoding="utf-8") as fh:
                body = fh.read()
            self.assertIn(NEW_HASH, body, path)
            self.assertNotIn(OLD_HASH, body, path)

    def test_signal_codes_mapping_unchanged(self):
        codes = lex.PARAMS["signal_codes"]
        self.assertEqual(codes.get("n_shape"), "NS")
        # §IDLE-EXIT（2026-12-31）：第 17 枚 NS 不变，第 18 枚 idle_exit=IX。
        self.assertEqual(codes.get("idle_exit"), "IX")
        self.assertEqual(len(codes), 18)


if __name__ == "__main__":
    unittest.main()
