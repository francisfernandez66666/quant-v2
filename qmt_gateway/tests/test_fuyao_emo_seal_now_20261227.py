# -*- coding: utf-8 -*-
"""test_fuyao_emo_seal_now_20261227.py — §FUYAO-EMO-SEAL-NOW（§438/§3）.

锁定：
  1. pregen.fetch_limit_stats_history 保留日期出处 fuyao_seal_rate_day，另产
     数值键 fuyao_seal_rate_now（= history[-1]）；空表 {}、非有限值不写键。
  2. rules_factor emo_seal_rate_now 改读数值新键；空 band/字符串/旧键 fail-closed。
  3. 临时合法 band（测试内构造，不写真实参数）按线性归一化给 [0,1] 分。
  4. 真实静态参数在 §4 精确值与证据落盘前仍 fuyao_limit_stats_bands={}、
     fuyao_limit_stats_enabled=false，17 个 fuyao 静态键集合不变；
     PARAMS_TEMPLATE 四张 band 表仍 {}；载体 Python 纯 ASCII。
"""
import importlib.util
import json
import math
import os
import sqlite3
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GW = os.path.dirname(HERE)
ROOT = os.path.dirname(GW)
sys.path.insert(0, GW)

import rules_factor as rf  # noqa: E402


def _load(name, rel):
    path = os.path.join(ROOT, rel)
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


pre = _load("fuyao_emo_seal_now_pregen", "scripts/pregen_carrier_factors_gz.py")

SCHEMA = """
CREATE TABLE ths_limit_up_stats_daily (
    trade_date TEXT, seal_rate REAL, open_stock_count INTEGER,
    limit_up_stock_count INTEGER, touched_limit_up_stock_count INTEGER,
    board_one INTEGER, board_two INTEGER, board_three INTEGER,
    board_four INTEGER, board_five_plus INTEGER,
    promo_two REAL, promo_three REAL, promo_four REAL, promo_five_plus REAL,
    exact_boards_json TEXT, timestamp_ms INTEGER, fetched_day TEXT
);
"""

WANT_FUYAO_KEYS = frozenset({
    "fuyao_buckets_enabled", "fuyao_buckets_max_age_days",
    "fuyao_buckets_min_coverage_pct", "fuyao_fin_bands", "fuyao_fin_enabled",
    "fuyao_hotlist_bands", "fuyao_hotlist_enabled",
    "fuyao_hotlist_max_age_days", "fuyao_limit_stats_bands",
    "fuyao_limit_stats_enabled", "fuyao_meta_enabled",
    "fuyao_meta_max_age_days", "fuyao_news_bands", "fuyao_news_enabled",
    "fuyao_news_max_age_days", "fuyao_news_risk_enabled",
    "fuyao_news_risk_min_abs_score",
})


class PregenSealRateNow(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="fuyao-seal-now-")
        self.addCleanup(self.tmp.cleanup)
        self.db = os.path.join(self.tmp.name, "trading.db")
        conn = sqlite3.connect(self.db)
        conn.executescript(SCHEMA)
        conn.commit()
        conn.close()
        self._old = pre.LOCAL_DB
        pre.LOCAL_DB = self.db
        self.addCleanup(lambda: setattr(pre, "LOCAL_DB", self._old))

    def _insert(self, rows):
        conn = sqlite3.connect(self.db)
        conn.executemany(
            "INSERT INTO ths_limit_up_stats_daily "
            "(trade_date, seal_rate, promo_two, promo_three) VALUES (?,?,?,?)",
            rows)
        conn.commit()
        conn.close()

    def test_numeric_now_equals_last_history_and_skips_null_rows(self):
        self._insert([
            ("20261221", 0.70, None, None),
            ("20261222", None, None, None),   # null seal_rate 不参与 seal
            ("20261223", 0.80, None, None),
            ("20261224", 0.66, None, None),
            ("20261225", 0.99, None, None),   # trade_date<day 盘前排除
        ])
        out = pre.fetch_limit_stats_history("20261225", lookback=20)
        self.assertEqual(out["fuyao_seal_rate_history"], [0.70, 0.80, 0.66])
        self.assertEqual(out["fuyao_seal_rate_day"], "20261224")
        self.assertEqual(out["fuyao_seal_rate_now"], 0.66)
        self.assertEqual(out["fuyao_seal_rate_now"],
                         out["fuyao_seal_rate_history"][-1])
        self.assertIsInstance(out["fuyao_seal_rate_now"], float)

    def test_empty_table_returns_empty_dict(self):
        self.assertEqual(pre.fetch_limit_stats_history("20261225"), {})

    def test_non_finite_latest_value_omits_now_key(self):
        # NaN 写入 sqlite 会变成 NULL（已被缺值过滤）；此处验证 Inf 非有限值不产新键。
        self._insert([
            ("20261223", 0.80, None, None),
            ("20261224", float("inf"), None, None),
        ])
        out = pre.fetch_limit_stats_history("20261225", lookback=20)
        self.assertEqual(out["fuyao_seal_rate_history"], [0.80, float("inf")])
        self.assertEqual(out["fuyao_seal_rate_day"], "20261224")
        self.assertNotIn("fuyao_seal_rate_now", out)
        self.assertFalse(math.isfinite(out["fuyao_seal_rate_history"][-1]))


class RulesFactorEmoSealNow(unittest.TestCase):
    def test_spec_reads_numeric_key_and_keeps_contract(self):
        spec = rf.FACTOR_LIBRARY["emo_seal_rate_now"]
        self.assertEqual(spec["input"], "fuyao_seal_rate_now")
        self.assertEqual(spec["missing_input"],
                         "fuyao latest numeric seal-rate snapshot")
        self.assertEqual(spec["kind"], "scalar_proxy")
        self.assertTrue(spec["direct"])
        self.assertEqual(spec["band_map"], "fuyao_limit_stats_bands")
        self.assertEqual(spec["windows"], [])
        self.assertIn("fuyao_seal_rate_now", rf.CTX_KEYS)
        self.assertNotIn("fuyao_seal_rate_day", rf.CTX_KEYS)

    def test_empty_band_string_old_key_and_bool_fail_closed(self):
        params = dict(rf.PARAMS_TEMPLATE)
        self.assertIsNone(rf.factor_input(
            params, {"fuyao_seal_rate_now": 0.7}, "emo_seal_rate_now"))
        # 日期串/字符串一律拒收（_as_number 不松绑）。
        params["fuyao_limit_stats_bands"] = {
            "emo_seal_rate_now": {"min": 0.2, "max": 0.9, "mode": "linear"}}
        self.assertIsNone(rf.factor_input(
            params, {"fuyao_seal_rate_now": "20261224"}, "emo_seal_rate_now"))
        # 旧快照（只有日期串旧键，没有数值新键）必须继续 None。
        self.assertIsNone(rf.factor_input(
            params, {"fuyao_seal_rate_day": "20261224"}, "emo_seal_rate_now"))
        self.assertIsNone(rf.factor_input(
            params, {"fuyao_seal_rate_day": 0.7}, "emo_seal_rate_now"))
        # 非有限数值（NaN/Inf）仍拒收。
        self.assertIsNone(rf.factor_input(
            params, {"fuyao_seal_rate_now": float("nan")},
            "emo_seal_rate_now"))
        self.assertIsNone(rf.factor_input(
            params, {"fuyao_seal_rate_now": float("inf")},
            "emo_seal_rate_now"))

    def test_synthetic_linear_band_scores(self):
        p = dict(rf.PARAMS_TEMPLATE)
        p["fuyao_limit_stats_bands"] = {
            "emo_seal_rate_now": {"min": 0.2, "max": 0.9, "mode": "linear"}}
        got = rf.factor_input(
            p, {"fuyao_seal_rate_now": 0.7}, "emo_seal_rate_now")
        self.assertIsNotNone(got)
        self.assertGreaterEqual(got["score"], 0.0)
        self.assertLessEqual(got["score"], 1.0)
        self.assertAlmostEqual(got["score"], (0.7 - 0.2) / (0.9 - 0.2),
                               places=6)
        # clamp 两端
        self.assertEqual(rf.factor_input(
            p, {"fuyao_seal_rate_now": 0.1}, "emo_seal_rate_now")["score"], 0.0)
        self.assertEqual(rf.factor_input(
            p, {"fuyao_seal_rate_now": 0.95}, "emo_seal_rate_now")["score"], 1.0)

    def test_bool_value_keeps_existing_scalar_score_behavior(self):
        # _as_number 保留 bool 供 boolean 读数；对应 band 存在时按原逻辑打分。
        p = dict(rf.PARAMS_TEMPLATE)
        p["fuyao_limit_stats_bands"] = {
            "emo_seal_rate_now": {"min": 0.2, "max": 0.9, "mode": "linear"}}
        # bool 在 linear 分支按 float(True)=1.0 计算（既有行为）；False→0.0。
        got_true = rf.factor_input(
            p, {"fuyao_seal_rate_now": True}, "emo_seal_rate_now")
        self.assertEqual(got_true["score"], 1.0)
        got_false = rf.factor_input(
            p, {"fuyao_seal_rate_now": False}, "emo_seal_rate_now")
        self.assertEqual(got_false["score"], 0.0)


class ParamsAndCarrierInvariants(unittest.TestCase):
    def test_template_band_maps_remain_empty(self):
        for key in ("fuyao_fin_bands", "fuyao_news_bands",
                    "fuyao_limit_stats_bands", "fuyao_hotlist_bands"):
            self.assertEqual(rf.PARAMS_TEMPLATE[key], {}, key)

    def test_static_params_fail_closed_and_17_keys_unchanged(self):
        path = os.path.join(GW, "local_executor_params.json")
        with open(path, encoding="utf-8") as fh:
            doc = json.load(fh)
        params = doc.get("params", doc)
        self.assertEqual(params["fuyao_limit_stats_bands"], {})
        self.assertIs(params["fuyao_limit_stats_enabled"], False)
        keys = {k for k in params if k.startswith("fuyao_")}
        self.assertEqual(keys, set(WANT_FUYAO_KEYS))
        self.assertEqual(len(keys), 17)
        # 体系 factor_defs 数量不变且 emo spec 已读新键。
        defs = params["factor_defs"]
        self.assertEqual(len(defs), 87)
        self.assertEqual(defs["emo_seal_rate_now"]["input"],
                         "fuyao_seal_rate_now")

    def test_carrier_python_pure_ascii(self):
        path = os.path.join(GW, "qmt_internal_strategy.py")
        raw = open(path, "rb").read()
        raw.decode("ascii")
        self.assertNotIn(b"\xe4", raw)


if __name__ == "__main__":
    unittest.main()
