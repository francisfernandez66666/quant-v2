# -*- coding: utf-8 -*-
"""test_fuyao_emo_hot_20261225.py — §FUYAO-LIMIT-STATS / §FUYAO-HOTLIST (batch C).

Locks:
  1. Limit-up stats history reads only trade_date < day and drops nulls.
  2. Hot-rank daily snapshot ignores hot_hour/skyrocket_hour sources, honors
     priority + max-age and never fabricates rank_change.
  3. bake_bakeables forwards the new keys from market into precalc.
  4. rules_factor kinds / ctx passthrough / band routing for C factors.
"""
import importlib.util
import json
import os
import sqlite3
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
GW = os.path.dirname(HERE)
ROOT = os.path.dirname(GW)
SCRIPTS = os.path.join(ROOT, "scripts")
sys.path.insert(0, GW)

import rules_factor as rf  # noqa: E402


def _load(name, rel):
    path = os.path.join(ROOT, rel)
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


pre = _load("fuyao_emo_pregen", "scripts/pregen_carrier_factors_gz.py")

SCHEMA = """
CREATE TABLE ths_limit_up_stats_daily (
    trade_date TEXT, seal_rate REAL, open_stock_count INTEGER,
    limit_up_stock_count INTEGER, touched_limit_up_stock_count INTEGER,
    board_one INTEGER, board_two INTEGER, board_three INTEGER,
    board_four INTEGER, board_five_plus INTEGER,
    promo_two REAL, promo_three REAL, promo_four REAL, promo_five_plus REAL,
    exact_boards_json TEXT, timestamp_ms INTEGER, fetched_day TEXT
);
CREATE TABLE ths_hot_rank_daily (
    day TEXT, ts_code TEXT, source TEXT, rank INTEGER, rank_change INTEGER,
    heat TEXT, rank_trend TEXT, sample_ts INTEGER, fetched_day TEXT
);
"""


class LimitStatsHistory(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="fuyao-limit-")
        self.addCleanup(self.tmp.cleanup)
        self.db = os.path.join(self.tmp.name, "trading.db")
        conn = sqlite3.connect(self.db)
        conn.executescript(SCHEMA)
        conn.executemany(
            "INSERT INTO ths_limit_up_stats_daily "
            "(trade_date, seal_rate, promo_two, promo_three) VALUES (?,?,?,?)",
            [("20261221", 0.70, 0.30, None),
             ("20261222", None, 0.35, 0.20),
             ("20261223", 0.80, None, 0.25),
             ("20261224", 0.75, 0.40, 0.30),
             ("20261225", 0.99, 0.99, 0.99)])
        conn.commit()
        conn.close()
        self._old = pre.LOCAL_DB
        pre.LOCAL_DB = self.db
        self.addCleanup(lambda: setattr(pre, "LOCAL_DB", self._old))

    def test_excludes_bake_day_and_skips_nulls(self):
        out = pre.fetch_limit_stats_history("20261225", lookback=20)
        self.assertEqual(out["fuyao_seal_rate_history"], [0.70, 0.80, 0.75])
        self.assertEqual(out["fuyao_promo_two_history"], [0.30, 0.35, 0.40])
        self.assertEqual(out["fuyao_promo_three_history"], [0.20, 0.25, 0.30])
        self.assertEqual(out["fuyao_seal_rate_day"], "20261224")
        # §FUYAO-EMO-SEAL-NOW（2026-12-27）：保留日期出处，另产出最新数值键（与 history[-1] 同值）。
        self.assertEqual(out["fuyao_seal_rate_now"], 0.75)

    def test_empty_table_returns_empty_without_keys(self):
        conn = sqlite3.connect(self.db)
        conn.execute("DELETE FROM ths_limit_up_stats_daily")
        conn.commit()
        conn.close()
        self.assertEqual(pre.fetch_limit_stats_history("20261225"), {})


class HotlistSnapshot(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="fuyao-hot-")
        self.addCleanup(self.tmp.cleanup)
        self.db = os.path.join(self.tmp.name, "trading.db")
        conn = sqlite3.connect(self.db)
        conn.executescript(SCHEMA)
        conn.executemany(
            "INSERT INTO ths_hot_rank_daily "
            "(day, ts_code, source, rank, rank_change) VALUES (?,?,?,?,?)",
            [("20261224", "600004.SZ", "skyrocket_day", 8, 3),
             ("20261224", "600004.SZ", "hot24", 5, 2),
             ("20261224", "300750.SZ", "hot24", 1, None),
             ("20261224", "000001.SZ", "hot_hour", 2, 1),
             ("20261224", "600519.SH", "skyrocket_hour", 3, 1),
             ("20261225", "600004.SZ", "hot24", 99, 0)])
        conn.commit()
        conn.close()
        self._old = pre.LOCAL_DB
        pre.LOCAL_DB = self.db
        self.addCleanup(lambda: setattr(pre, "LOCAL_DB", self._old))

    def _params(self, enabled=True, max_age=3):
        return {"fuyao_hotlist_enabled": enabled,
                "fuyao_hotlist_max_age_days": max_age}

    def test_off_returns_empty(self):
        self.assertEqual(pre.fetch_fuyao_hotlist_snapshot(
            "20261225", self._params(False, 3)), {})
        self.assertEqual(pre.fetch_fuyao_hotlist_snapshot(
            "20261225", self._params(True, 0)), {})

    def test_priority_sources_and_no_hour(self):
        out = pre.fetch_fuyao_hotlist_snapshot("20261225", self._params())
        self.assertEqual(set(out), {"600004", "300750"})
        self.assertEqual(out["600004"]["fuyao_hot_rank"], 5.0)
        self.assertEqual(out["600004"]["fuyao_hot_rank_chg"], 2.0)
        self.assertEqual(out["600004"]["fuyao_hot_rank_day"], "20261224")
        self.assertEqual(out["300750"]["fuyao_hot_rank"], 1.0)
        self.assertNotIn("fuyao_hot_rank_chg", out["300750"])
        self.assertNotIn("000001", out)
        self.assertNotIn("600519", out)

    def test_stale_returns_empty(self):
        out = pre.fetch_fuyao_hotlist_snapshot(
            "20261230", self._params(True, 3))
        self.assertEqual(out, {})


class BakeBakeablesForwarding(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="fuyao-bake-")
        self.addCleanup(self.tmp.cleanup)
        self.db = os.path.join(self.tmp.name, "trading.db")
        conn = sqlite3.connect(self.db)
        conn.executescript(SCHEMA)
        conn.commit()
        conn.close()
        self._old = (pre.LOCAL_DB, pre.BUILD_DIR)
        pre.LOCAL_DB = self.db
        pre.BUILD_DIR = self.tmp.name
        self.addCleanup(self._restore)

    def _restore(self):
        pre.LOCAL_DB, pre.BUILD_DIR = self._old

    def test_new_keys_forwarded_from_market(self):
        market = {
            "fuyao_limit_stats": {
                "fuyao_seal_rate_history": [0.70, 0.75],
                "fuyao_seal_rate_day": "20261224",
                "fuyao_seal_rate_now": 0.72,
            },
            "fuyao_hotlist": {"600004": {
                "fuyao_hot_rank": 5.0, "fuyao_hot_rank_chg": 2.0,
                "fuyao_hot_rank_day": "20261224"}},
            "fuyao_news": {"600004": {
                "fuyao_news_count": 3.0, "fuyao_news_neg": 1.0,
                "fuyao_news_day": "20261224"}},
        }
        out = pre.bake_bakeables("600004", {}, {}, market, day="20261225")
        self.assertEqual(out["fuyao_seal_rate_history"], [0.70, 0.75])
        self.assertEqual(out["fuyao_seal_rate_day"], "20261224")
        self.assertEqual(out["fuyao_seal_rate_now"], 0.72)
        self.assertEqual(out["fuyao_hot_rank"], 5.0)
        self.assertEqual(out["fuyao_hot_rank_chg"], 2.0)
        self.assertEqual(out["fuyao_hot_rank_day"], "20261224")
        self.assertEqual(out["fuyao_news_count"], 3.0)
        self.assertEqual(out["fuyao_news_neg"], 1.0)
        self.assertEqual(out["fuyao_news_day"], "20261224")

    def test_empty_market_writes_no_fuyao_keys(self):
        out = pre.bake_bakeables("600004", {}, {}, {}, day="20261225")
        self.assertFalse(any(k.startswith("fuyao_") for k in out))


class FactorsAndContext(unittest.TestCase):
    def test_factor_kinds_and_series_scope(self):
        for fid in ("emo_seal_rate", "emo_promo_two", "emo_promo_three"):
            self.assertEqual(rf.FACTOR_LIBRARY[fid]["kind"], "series")
            self.assertNotEqual(rf.FACTOR_LIBRARY[fid]["kind"],
                                "time_series_percentile")
        for fid in ("emo_seal_rate_now", "HotRank", "HotRankChg"):
            spec = rf.FACTOR_LIBRARY[fid]
            self.assertEqual(spec["kind"], "scalar_proxy")
            self.assertIn(spec["band_map"], ("fuyao_limit_stats_bands",
                                              "fuyao_hotlist_bands"))

    def test_ctx_keys_include_new_inputs(self):
        # §FUYAO-EMO-SEAL-NOW：CTX_KEYS 由 FACTOR_LIBRARY 自动派生，改为数值新键；
        # 日期键不再被任何 spec 引用，故不在 CTX_KEYS（出处透传仍可保留在 build_context）。
        for key in ("fuyao_news_count", "fuyao_news_neg",
                    "fuyao_seal_rate_history",
                    "fuyao_promo_two_history", "fuyao_promo_three_history",
                    "fuyao_seal_rate_now", "fuyao_hot_rank",
                    "fuyao_hot_rank_chg"):
            self.assertIn(key, rf.CTX_KEYS, key)
        self.assertNotIn("fuyao_seal_rate_day", rf.CTX_KEYS)

    def test_build_context_passthrough_present(self):
        src = open(os.path.join(GW, "qmt_internal_strategy.py"),
                   encoding="utf-8").read()
        for key in ("fuyao_news_count", "fuyao_news_neg", "fuyao_news_notice",
                    "fuyao_news_day", "fuyao_seal_rate_history",
                    "fuyao_promo_two_history", "fuyao_promo_three_history",
                    "fuyao_seal_rate_day", "fuyao_seal_rate_now",
                    "fuyao_hot_rank", "fuyao_hot_rank_chg", "fuyao_hot_rank_day"):
            self.assertIn('"%s": pre.get("%s")' % (key, key), src, key)

    def test_empty_band_maps_decline(self):
        params = dict(rf.PARAMS_TEMPLATE)
        self.assertIsNone(rf.factor_input(
            params, {"fuyao_hot_rank": 5.0}, "HotRank"))
        self.assertIsNone(rf.factor_input(
            params, {"fuyao_seal_rate_now": 0.7}, "emo_seal_rate_now"))
        # 旧快照只带日期串/旧键（没有新数值键）时必须继续 fail-closed 返回 None。
        self.assertIsNone(rf.factor_input(
            params, {"fuyao_seal_rate_day": "20261224"}, "emo_seal_rate_now"))
        params["fuyao_hotlist_bands"] = {"HotRank": {"min": 1, "max": 10}}
        got = rf.factor_input(params, {"fuyao_hot_rank": 5.0}, "HotRank")
        self.assertEqual(got["score"], 1.0)

    def test_pregen_never_consumes_hour_periods(self):
        # Only the comment mentions hot_hour/skyrocket_hour; query strings use
        # the allowed daily sources exclusively.
        src = open(os.path.join(SCRIPTS, "pregen_carrier_factors_gz.py"),
                   encoding="utf-8").read()
        self.assertIn("source IN ('hot24','skyrocket_day','history')", src)
        self.assertNotIn("'hot_hour'", src)
        self.assertNotIn("'skyrocket_hour'", src)


if __name__ == "__main__":
    unittest.main()
