# -*- coding: utf-8 -*-
"""test_fuyao_meta_buckets_20261225.py — §FUYAO-META-BUCKETS (batch A, 2026-12-25).

Locks ticker metadata / official industry+concept bucket plumbing:
  1. 17 static keys + default-off / runtime key placement.
  2. gen_industry_buckets_gz: official snapshot fresh -> used; stale/low
     coverage -> old multi-source fallback; fuyao_buckets_day only ever written
     to local_executor_buckets.json top-level, never to the static params JSON.
  3. pregen fetch_listed_days_fuyao + _sync_default_account_runtime freshness.
  4. hot reload runtime-key whitelists.
"""
import contextlib
import importlib.util
import io
import json
import os
import sqlite3
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
GW = os.path.dirname(HERE)
ROOT = os.path.dirname(GW)
SCRIPTS = os.path.join(ROOT, "scripts")
sys.path.insert(0, GW)

import local_executor as lex  # noqa: E402


def _load(name, rel):
    path = os.path.join(ROOT, rel)
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


gib = _load("fuyao_meta_gen_buckets", "scripts/gen_industry_buckets_gz.py")
pre = _load("fuyao_meta_pregen", "scripts/pregen_carrier_factors_gz.py")
hr = _load("fuyao_meta_hotreload", "scripts/carrier_hot_reload_gz.py")

MEMBERS_SCHEMA = """
CREATE TABLE ths_index_members (
    day TEXT, index_code TEXT, index_name TEXT, tag TEXT, stock_code TEXT
);
"""
TICKERS_SCHEMA = """
CREATE TABLE ths_tickers (
    ts_code TEXT, ticker TEXT, name TEXT, exchange TEXT, asset_type TEXT,
    currency TEXT, list_date TEXT, end_date TEXT, last_trade_date TEXT,
    last_delivery_date TEXT, fetched_day TEXT
);
"""

OLD_IND = {"000001": "旧银行", "600000": "旧银行", "300750": "旧电气"}


def _make_members_db(path, day, with_concept=True):
    conn = sqlite3.connect(path)
    conn.executescript(MEMBERS_SCHEMA)
    rows = [
        (day, "I1", "银行", "industry", "000001.SZ"),
        (day, "I1", "银行", "industry", "600000.SH"),
        (day, "I2", "电子", "industry", "300750.SZ"),
        (day, "C10", "宽概念", "cn_concept", "000001.SZ"),
        (day, "C10", "宽概念", "cn_concept", "600000.SH"),
        (day, "C10", "宽概念", "cn_concept", "300750.SZ"),
        (day, "C20", "窄概念B", "cn_concept", "000001.SZ"),
        (day, "C05", "窄概念A", "cn_concept", "000001.SZ"),
        (day, "C30", "电子概念", "cn_concept", "600000.SH"),
        (day, "C30", "电子概念", "cn_concept", "300750.SZ"),
    ]
    if not with_concept:
        rows = [r for r in rows if r[3] != "cn_concept"]
    conn.executemany(
        "INSERT INTO ths_index_members VALUES (?,?,?,?,?)", rows)
    conn.commit()
    conn.close()


class StaticContract(unittest.TestCase):
    # §FUYAO-LLM-WIRING 阶段 1 审批白名单：仅这 2 个键允许非默认值，其余 15 键维持默认关/0/空。
    APPROVED_ON = {"fuyao_news_risk_enabled": True,
                   "fuyao_news_risk_min_abs_score": 0.7,
                   "fuyao_fin_enabled": True}

    def test_all_17_keys_default_off(self):
        off = ["fuyao_meta_enabled", "fuyao_buckets_enabled",
               "fuyao_news_enabled",
               "fuyao_limit_stats_enabled", "fuyao_hotlist_enabled"]
        zero = ["fuyao_meta_max_age_days", "fuyao_buckets_max_age_days",
                "fuyao_buckets_min_coverage_pct", "fuyao_news_max_age_days",
                "fuyao_hotlist_max_age_days"]
        maps = ["fuyao_news_bands",
                "fuyao_limit_stats_bands", "fuyao_hotlist_bands"]
        for k in off:
            self.assertIs(lex.PARAMS[k], False, k)
        for k in zero:
            self.assertEqual(lex.PARAMS[k], 0, k)
        for k in maps:
            self.assertEqual(lex.PARAMS[k], {}, k)
        for k, want in self.APPROVED_ON.items():
            self.assertEqual(lex.PARAMS[k], want, k)
        self.assertEqual(sorted(lex.PARAMS["fuyao_fin_bands"].keys()), sorted(["RDRatio", "FCF", "FCFYield", "Accruals", "DebtRatioQ", "EquityMultiplier", "GrossMarginQ", "NetMarginQ"]))

    def test_runtime_key_only_in_shared_whitelists(self):
        self.assertIn("fuyao_buckets_day", hr.RUNTIME_PARAM_KEYS)
        self.assertIn("fuyao_buckets_day", hr.SHARED_RUNTIME_KEYS)
        self.assertNotIn("fuyao_buckets_day", hr.ACCOUNT_RUNTIME_KEYS)
        self.assertNotIn("fuyao_buckets_day", hr.RETIRED_PARAM_KEYS)
        raw = open(os.path.join(GW, "local_executor_params.json"),
                   encoding="utf-8").read()
        self.assertNotIn('"fuyao_buckets_day"', raw)

    def test_source_chain_registers_new_keys(self):
        knobs = open(os.path.join(ROOT, "internal", "config", "carrier_knobs.go"),
                     encoding="utf-8").read()
        dmain = open(os.path.join(ROOT, "cmd", "derive_carrier_params", "main.go"),
                     encoding="utf-8").read()
        derive = open(os.path.join(SCRIPTS, "derive_carrier_params.py"),
                      encoding="utf-8").read()
        for accessor in ("CarrierFuyaoMetaEnabled", "CarrierFuyaoBucketsEnabled"):
            self.assertIn(accessor, knobs)
            self.assertIn(accessor, dmain)
        for k in ("fuyao_meta_enabled", "fuyao_buckets_enabled"):
            self.assertIn(k, dmain)
            self.assertIn(k, derive)
        gen = open(os.path.join(SCRIPTS, "gen_industry_buckets_gz.py"),
                   encoding="utf-8").read()
        self.assertIn("--fuyao-db", gen)
        self.assertIn("--target-day", gen)
        self.assertIn("BUCKETS_CONCEPT_FALLBACK", gen)
        self.assertIn("BUCKETS_FUYAO_SKIP", gen)
        self.assertIn("BUCKETS_FUYAO_FALLBACK", gen)


class GenBucketsOfficial(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="fuyao-buckets-")
        self.addCleanup(self.tmp.cleanup)
        self.build = os.path.join(self.tmp.name, "build")
        os.makedirs(os.path.join(self.build, "qmt_gateway"))
        self.params_path = os.path.join(
            self.build, "qmt_gateway", "local_executor_params.json")
        self.buckets_path = os.path.join(
            self.build, "qmt_gateway", "local_executor_buckets.json")
        self.db = os.path.join(self.tmp.name, "trading.db")

    def _write_params(self, enabled=True, max_age=3, min_cov=50.0):
        doc = {"params": {
            "symbols": ["000001", "600000", "300750"],
            "industry_map": {}, "concept_map": {},
            "fuyao_buckets_enabled": enabled,
            "fuyao_buckets_max_age_days": max_age,
            "fuyao_buckets_min_coverage_pct": min_cov,
        }}
        with open(self.params_path, "w", encoding="utf-8") as fh:
            json.dump(doc, fh)

    def _run(self, day="20261225", target="20261225"):
        self._write_params()
        self._write_params(**self._params_kwargs())
        out = io.StringIO()
        old = lambda: (dict(OLD_IND), "old")
        with mock.patch.object(gib, "src_baostock", side_effect=old), \
             mock.patch.object(gib, "src_em", side_effect=lambda: ({}, "em")), \
             mock.patch.object(gib, "src_xq", side_effect=lambda miss: ({}, "xq")), \
             mock.patch.object(sys, "argv", [
                 "gen_industry_buckets_gz.py", "--build-dir", self.build,
                 "--fuyao-db", self.db, "--target-day", target]), \
             contextlib.redirect_stdout(out):
            gib.main()
        return out.getvalue()

    def _params_kwargs(self):
        return getattr(self, "_want_params", {"enabled": True, "max_age": 3,
                                             "min_cov": 50.0})

    def _main_with(self, enabled=True, max_age=3, min_cov=50.0,
                   day="20261225", target="20261225"):
        self._params_kwargs = lambda: {"enabled": enabled, "max_age": max_age,
                                       "min_cov": min_cov}
        return self._run(day=day, target=target)

    def _read(self, path):
        with open(path, encoding="utf-8") as fh:
            return json.load(fh)

    def test_official_selection_and_tie_break(self):
        _make_members_db(self.db, "20261225")
        out = gib._fuyao_official(
            self.db, "20261225", ["000001", "600000", "300750"], 3, 50.0)
        self.assertIsNotNone(out)
        self.assertTrue(out["industry_ok"])
        self.assertTrue(out["concept_ok"])
        self.assertEqual(out["industry"], {"000001": "银行", "600000": "银行",
                                          "300750": "电子"})
        # 主概念: smallest member count wins; equal count -> smaller index_code.
        self.assertEqual(out["concept"]["000001"], "窄概念A")
        self.assertEqual(out["concept"]["600000"], "电子概念")
        # C30 (2 members) beats C10 (3 members) for 300750.
        self.assertEqual(out["concept"]["300750"], "电子概念")

    def test_official_fresh_writes_top_level_day_only_to_buckets(self):
        _make_members_db(self.db, "20261225")
        out_buf = io.StringIO()
        with mock.patch.object(gib, "src_baostock",
                               side_effect=lambda: (dict(OLD_IND), "old")), \
             mock.patch.object(gib, "src_em", side_effect=lambda: ({}, "em")), \
             mock.patch.object(gib, "src_xq", side_effect=lambda miss: ({}, "xq")), \
             mock.patch.object(sys, "argv", [
                 "gen_industry_buckets_gz.py", "--build-dir", self.build,
                 "--fuyao-db", self.db, "--target-day", "20261225"]), \
             contextlib.redirect_stdout(out_buf):
            self._write_params()
            gib.main()
        buckets = self._read(self.buckets_path)
        self.assertEqual(buckets.get("fuyao_buckets_day"), "20261225")
        self.assertEqual(buckets["industry_map"]["000001"], "银行")
        self.assertEqual(buckets["industry_map"]["000001.SZ"], "银行")
        self.assertEqual(buckets["industry_map"]["SZ000001"], "银行")
        self.assertEqual(buckets["concept_map"]["000001"], "窄概念A")
        self.assertEqual(buckets["concept_map"]["000001.SZ"], "窄概念A")
        self.assertEqual(buckets["concept_map"]["SZ000001"], "窄概念A")
        params = self._read(self.params_path)
        self.assertNotIn("fuyao_buckets_day", params["params"])
        self.assertEqual(params["params"]["industry_map"]["000001"], "银行")

    def test_switch_off_keeps_old_path_without_fuyao_day(self):
        _make_members_db(self.db, "20261225")
        out_buf = io.StringIO()
        with mock.patch.object(gib, "src_baostock",
                               side_effect=lambda: (dict(OLD_IND), "old")), \
             mock.patch.object(gib, "src_em", side_effect=lambda: ({}, "em")), \
             mock.patch.object(gib, "src_xq", side_effect=lambda miss: ({}, "xq")), \
             mock.patch.object(sys, "argv", [
                 "gen_industry_buckets_gz.py", "--build-dir", self.build,
                 "--fuyao-db", self.db, "--target-day", "20261225"]), \
             contextlib.redirect_stdout(out_buf):
            self._write_params(enabled=False)
            gib.main()
        buckets = self._read(self.buckets_path)
        self.assertNotIn("fuyao_buckets_day", buckets)
        self.assertEqual(buckets["industry_map"]["000001"], "旧银行")
        self.assertEqual(buckets["concept_map"], buckets["industry_map"])

    def test_stale_snapshot_falls_back_and_logs(self):
        _make_members_db(self.db, "20261220")
        out_buf = io.StringIO()
        with mock.patch.object(gib, "src_baostock",
                               side_effect=lambda: (dict(OLD_IND), "old")), \
             mock.patch.object(gib, "src_em", side_effect=lambda: ({}, "em")), \
             mock.patch.object(gib, "src_xq", side_effect=lambda miss: ({}, "xq")), \
             mock.patch.object(sys, "argv", [
                 "gen_industry_buckets_gz.py", "--build-dir", self.build,
                 "--fuyao-db", self.db, "--target-day", "20261225"]), \
             contextlib.redirect_stdout(out_buf):
            self._write_params(max_age=3)
            gib.main()
        text = out_buf.getvalue()
        self.assertIn("BUCKETS_FUYAO_SKIP reason=stale", text)
        self.assertIn("BUCKETS_FUYAO_FALLBACK", text)
        buckets = self._read(self.buckets_path)
        self.assertNotIn("fuyao_buckets_day", buckets)
        self.assertEqual(buckets["industry_map"]["000001"], "旧银行")

    def test_low_concept_coverage_falls_back_concept_only(self):
        # No concept rows: industry 3/3=100%, concept 0% < 50 => concept fallback.
        _make_members_db(self.db, "20261225", with_concept=False)
        out_buf = io.StringIO()
        with mock.patch.object(gib, "src_baostock",
                               side_effect=lambda: (dict(OLD_IND), "old")), \
             mock.patch.object(gib, "src_em", side_effect=lambda: ({}, "em")), \
             mock.patch.object(gib, "src_xq", side_effect=lambda miss: ({}, "xq")), \
             mock.patch.object(sys, "argv", [
                 "gen_industry_buckets_gz.py", "--build-dir", self.build,
                 "--fuyao-db", self.db, "--target-day", "20261225"]), \
             contextlib.redirect_stdout(out_buf):
            self._write_params(min_cov=50.0)
            gib.main()
        text = out_buf.getvalue()
        self.assertIn("BUCKETS_CONCEPT_FALLBACK", text)
        buckets = self._read(self.buckets_path)
        self.assertEqual(buckets["fuyao_buckets_day"], "20261225")
        self.assertEqual(buckets["industry_map"]["000001"], "银行")
        self.assertEqual(buckets["concept_map"]["000001"], "旧银行")

    def test_zero_threshold_skips_official(self):
        out_buf = io.StringIO()
        with contextlib.redirect_stdout(out_buf):
            got = gib._fuyao_official(self.db, "20261225", ["000001"], 0, 50.0)
        self.assertIsNone(got)
        self.assertIn("BUCKETS_FUYAO_SKIP reason=disabled_or_zero",
                      out_buf.getvalue())


class ListedDaysFuyao(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="fuyao-listed-")
        self.addCleanup(self.tmp.cleanup)
        self.db = os.path.join(self.tmp.name, "trading.db")
        conn = sqlite3.connect(self.db)
        conn.executescript(TICKERS_SCHEMA)
        conn.executemany(
            "INSERT INTO ths_tickers VALUES (?,?,?,?,?,?,?,?,?,?,?)",
            [("000001.SZ", "000001", "平安银行", "SZ", "a-share", "CNY",
              "1991-04-03", None, None, None, "20261225"),
             ("600000.SH", "600000", "ST 测试", "SH", "a-share", "CNY",
              "1999-11-10", None, None, None, "20261225"),
             ("300750.SZ", "300750", "宁德时代", "SZ", "index", "CNY",
              "2018-06-11", None, None, None, "20261225"),
             ("000002.SZ", "000002", "万科A", "SZ", "a-share", "CNY",
              "1991-01-29", None, None, None, "20261210")])
        conn.commit()
        conn.close()
        self._old_db = pre.LOCAL_DB
        pre.LOCAL_DB = self.db
        self.addCleanup(lambda: setattr(pre, "LOCAL_DB", self._old_db))

    def _params(self, enabled=True, max_age=3):
        return {"fuyao_meta_enabled": enabled,
                "fuyao_meta_max_age_days": max_age}

    def test_off_returns_empty(self):
        self.assertEqual(pre.fetch_listed_days_fuyao("20261225", {}), {})
        self.assertEqual(
            pre.fetch_listed_days_fuyao("20261225", self._params(False, 3)), {})
        self.assertEqual(
            pre.fetch_listed_days_fuyao("20261225", self._params(True, 0)), {})

    def test_fresh_rows_parsed_and_stale_skipped(self):
        out = pre.fetch_listed_days_fuyao("20261225", self._params(True, 3))
        self.assertIn("000001", out)
        self.assertIn("600000", out)
        self.assertNotIn("300750", out)  # asset_type != a-share
        self.assertNotIn("000002", out)  # fetched_day stale (15 days)
        rec = out["000001"]
        self.assertEqual(rec["listing_day"], "19910403")
        self.assertEqual(rec["ticker_day"], "20261225")
        self.assertFalse(rec["is_st_name"])
        self.assertGreater(rec["listed_days"], 0)
        self.assertTrue(out["600000"]["is_st_name"])
        # gap between 20261225 and 20261210 = 15 > max_age 30? keep within:
        out30 = pre.fetch_listed_days_fuyao("20261225", self._params(True, 30))
        self.assertIn("000002", out30)


class SyncRuntimeBuckets(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="fuyao-syncrt-")
        self.addCleanup(self.tmp.cleanup)
        self.data = self.tmp.name
        self.build = os.path.join(self.data, "build")
        os.makedirs(os.path.join(self.build, "qmt_gateway"))
        self._orig = (pre.DATA_DIR, pre.PARAMS_PATH, pre.DEFAULT_ACCOUNT_UID)
        pre.DATA_DIR = self.data
        pre.PARAMS_PATH = os.path.join(
            self.build, "qmt_gateway", "local_executor_params.json")
        pre.DEFAULT_ACCOUNT_UID = "u_test"
        self.addCleanup(self._restore)
        self.acct_path = os.path.join(
            self.data, "accounts", "u_test", "carrier_params_runtime.json")

    def _restore(self):
        pre.DATA_DIR, pre.PARAMS_PATH, pre.DEFAULT_ACCOUNT_UID = self._orig

    def _write_buckets(self, day, include=True):
        doc = {"industry_map": {"000001": "银行"},
               "concept_map": {"000001": "概念"}}
        if include:
            doc["fuyao_buckets_day"] = day
        with open(os.path.join(self.build, "qmt_gateway",
                               "local_executor_buckets.json"),
                  "w", encoding="utf-8") as fh:
            json.dump(doc, fh)

    def _read_runtime(self):
        with open(self.acct_path, encoding="utf-8") as fh:
            return json.load(fh)["params"]

    def test_fresh_official_syncs_day_and_maps(self):
        today = pre._beijing_day()
        self._write_buckets(today)
        pre._sync_default_account_runtime(
            {"fuyao_buckets_enabled": True,
             "fuyao_buckets_max_age_days": 3}, ["000001"])
        params = self._read_runtime()
        self.assertEqual(params["fuyao_buckets_day"], today)
        self.assertEqual(params["industry_map"], {"000001": "银行"})
        self.assertEqual(params["concept_map"], {"000001": "概念"})

    def test_stale_or_disabled_does_not_sync_new_key(self):
        today = pre._beijing_day()
        self._write_buckets("20200101")
        pre._sync_default_account_runtime(
            {"fuyao_buckets_enabled": True,
             "fuyao_buckets_max_age_days": 3}, ["000001"])
        self.assertNotIn("fuyao_buckets_day", self._read_runtime())
        self._write_buckets(today)
        pre._sync_default_account_runtime(
            {"fuyao_buckets_enabled": False,
             "fuyao_buckets_max_age_days": 3}, ["000001"])
        self.assertNotIn("fuyao_buckets_day", self._read_runtime())


if __name__ == "__main__":
    unittest.main()
