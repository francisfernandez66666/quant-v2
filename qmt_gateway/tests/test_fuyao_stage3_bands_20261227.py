# -*- coding: utf-8 -*-
"""§FUYAO-STAGE3-BANDS（§435）：8 个 financial band 精确值与规则行为腿测试。"""
import json
import os
import sys
import unittest

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, ROOT)

import rules_factor as rf  # noqa: E402


WANT_FIN_BANDS = {
    "RDRatio": {"scale": 0.190081},
    "FCF": {"scale": 4518140605.710001},
    "FCFYield": {"scale": 0.180138},
    "Accruals": {"offset": 0.12334, "scale": 0.194028},
    "DebtRatioQ": {"offset": 0.882562, "scale": 0.76221},
    "EquityMultiplier": {"offset": 7.31165, "scale": 6.191618},
    "GrossMarginQ": {"scale": 0.625614},
    "NetMarginQ": {"scale": 0.380078},
}


class FuyaoStage3BandsTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        p = os.path.join(ROOT, "local_executor_params.json")
        with open(p, encoding="utf-8") as fh:
            doc = json.load(fh)
        cls.params = doc.get("params", doc)

    def test_approved_fin_bands_exact_and_scoreable(self):
        p = self.params
        self.assertIs(p["fuyao_fin_enabled"], True)
        self.assertEqual(p["fuyao_fin_bands"], WANT_FIN_BANDS)
        self.assertIs(p["fuyao_news_enabled"], False)
        self.assertEqual(p["fuyao_news_bands"], {})
        self.assertIs(p["fuyao_limit_stats_enabled"], False)
        self.assertEqual(p["fuyao_limit_stats_bands"], {})
        self.assertIs(p["fuyao_hotlist_enabled"], False)
        self.assertEqual(p["fuyao_hotlist_bands"], {})
        self.assertIs(p["fuyao_news_risk_enabled"], True)
        self.assertEqual(float(p["fuyao_news_risk_min_abs_score"]), 0.7)

        defs = p["factor_defs"]
        for fid, band in sorted(WANT_FIN_BANDS.items()):
            field = defs[fid]["field"]
            # 中点值（有 offset 走反向线性、无 offset 走正向线性）
            if "offset" in band:
                mid_val = band["offset"] - 0.5 * band["scale"]
            else:
                mid_val = 0.5 * band["scale"]
            out = rf.factor_input(p, {"fin_pit": {field: mid_val}}, fid)
            self.assertIsInstance(out, dict, fid)
            self.assertAlmostEqual(out["score"], 0.5, places=6, msg=fid)
            # 模板未写 band 时必须 fail-closed 返回 None
            tpl = dict(rf.PARAMS_TEMPLATE)
            tpl["factor_defs"] = defs
            tpl["fuyao_fin_bands"] = {}
            self.assertIsNone(rf.factor_input(tpl, {"fin_pit": {field: mid_val}}, fid), fid)

    def test_scalar_linear_clamp_and_half_open(self):
        spec = {"kind": "scalar_proxy"}
        # linear：中点 0.5、两端 clamp、高<=低 返回 None
        lin = {"min": 10.0, "max": 20.0, "mode": "linear"}
        p = {"scalar_bands": {"x": lin}}
        self.assertAlmostEqual(rf._scalar_score(p, "x", 15.0, spec)["score"], 0.5, places=6)
        self.assertEqual(rf._scalar_score(p, "x", 5.0, spec)["score"], 0.0)
        self.assertEqual(rf._scalar_score(p, "x", 25.0, spec)["score"], 1.0)
        # 非 linear：半开区间 [min, max)
        ho = {"min": 10.0, "max": 20.0}
        p2 = {"scalar_bands": {"x": ho}}
        self.assertEqual(rf._scalar_score(p2, "x", 10.0, spec)["score"], 1.0)
        self.assertEqual(rf._scalar_score(p2, "x", 19.99, spec)["score"], 1.0)
        self.assertEqual(rf._scalar_score(p2, "x", 20.0, spec)["score"], 0.0)
        self.assertEqual(rf._scalar_score(p2, "x", 9.99, spec)["score"], 0.0)
        # 缺 band -> None；emo_seal_rate_now 空 limit_stats band 下为 None（§FUYAO-EMO-SEAL-NOW 改读数值新键）
        self.assertIsNone(rf._scalar_score({}, "x", 15.0, spec))
        self.assertIsNone(rf.factor_input(self.params, {"fuyao_seal_rate_now": 0.7}, "emo_seal_rate_now"))


if __name__ == "__main__":
    unittest.main()
