# test_risk_list_daily_20261218.py — §FACAI-BOX-SIGNALS C 当日口径锁（2026-12-18）。
import importlib.util
import os
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
SCRIPT = os.path.join(REPO, "scripts", "gen_carrier_risk_list.py")


def _load():
    spec = importlib.util.spec_from_file_location("risk_daily_20261218", SCRIPT)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class RiskListDailyTest(unittest.TestCase):
    def setUp(self):
        self.mod = _load()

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


if __name__ == "__main__":
    unittest.main()
