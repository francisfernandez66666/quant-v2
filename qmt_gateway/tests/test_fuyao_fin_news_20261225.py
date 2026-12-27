# -*- coding: utf-8 -*-
"""test_fuyao_fin_news_20261225.py — §FUYAO-FIN / §FUYAO-NEWS (batch B, 2026-12-25).

Locks:
  1. PIT financial fields never leak future disclosures; report_date_ms must be
     strictly after period_end and <= bake_day; missing fields never become 0.
  2. News snapshot max-age/off semantics; missing/na fields not fabricated.
  3. rules_factor new factor registration + dedicated band_map routing (old
     tables untouched; empty new band map = abstain).
  4. factor_defs JSON 2-way symmetry (new ids appended, 87 total).
  5. _shared_risk_list optional fuyao risk addition only when enabled/threshold.
"""
import importlib.util
import io
import contextlib
import json
import os
import sqlite3
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
GW = os.path.dirname(HERE)
ROOT = os.path.dirname(GW)
SCRIPTS = os.path.join(ROOT, "scripts")
sys.path.insert(0, GW)

import rules_factor as rf  # noqa: E402

BJ = timezone(timedelta(hours=8))


def _load(name, rel):
    path = os.path.join(ROOT, rel)
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


pre = _load("fuyao_fin_pregen", "scripts/pregen_carrier_factors_gz.py")
hr = _load("fuyao_fin_hotreload", "scripts/carrier_hot_reload_gz.py")

NEW_FACTORS = [
    "RDRatio", "FCF", "FCFYield", "Accruals", "DebtRatioQ",
    "EquityMultiplier", "GrossMarginQ", "NetMarginQ", "NoticeNeg", "NoticeHeat",
    "emo_seal_rate", "emo_promo_two", "emo_promo_three", "emo_seal_rate_now",
    "HotRank", "HotRankChg",
]
NEW_BAND_MAPS = ["fuyao_fin_bands", "fuyao_news_bands",
                 "fuyao_limit_stats_bands", "fuyao_hotlist_bands"]

FIN_SCHEMA = """
CREATE TABLE ths_fin_income (
    ts_code TEXT, period_end TEXT, report_date_ms INTEGER,
    operating_income REAL, operating_costs REAL,
    research_and_development_expenses REAL, net_profit REAL
);
CREATE TABLE ths_fin_balance (
    ts_code TEXT, period_end TEXT, report_date_ms INTEGER,
    assets_total REAL, total_debt REAL, holder_equity_total REAL
);
CREATE TABLE ths_fin_cashflow (
    ts_code TEXT, period_end TEXT, report_date_ms INTEGER,
    act_cash_flow_net REAL, pay_fixed_assets_etc_cash REAL
);
CREATE TABLE daily (ts_code TEXT, trade_date TEXT, close REAL);
CREATE TABLE ths_stock_news_daily (
    day TEXT, ts_code TEXT, notice_cnt INTEGER, flash_cnt INTEGER, neg_cnt INTEGER
);
CREATE TABLE ths_stock_news_risk (
    day TEXT, ts_code TEXT, abs_score REAL, src TEXT, model_version TEXT,
    fetched_day TEXT
);
"""


def _ms(year, month, day):
    return int(datetime(year, month, day, 0, 0, tzinfo=BJ).timestamp() * 1000)


class FactorRegistration(unittest.TestCase):
    def test_new_factors_in_library_with_kinds_and_band_maps(self):
        for fid in NEW_FACTORS:
            self.assertIn(fid, rf.FACTOR_LIBRARY, fid)
        for fid in ("RDRatio", "FCF", "Accruals", "DebtRatioQ"):
            spec = rf.FACTOR_LIBRARY[fid]
            self.assertEqual(spec["kind"], "financial")
            self.assertEqual(spec["band_map"], "fuyao_fin_bands")
        for fid in ("NoticeNeg", "NoticeHeat"):
            self.assertEqual(rf.FACTOR_LIBRARY[fid]["kind"], "scalar_proxy")
            self.assertEqual(rf.FACTOR_LIBRARY[fid]["band_map"], "fuyao_news_bands")
        for fid in ("emo_seal_rate", "emo_promo_two", "emo_promo_three"):
            self.assertEqual(rf.FACTOR_LIBRARY[fid]["kind"], "series")
        for fid in ("emo_seal_rate_now", "HotRank", "HotRankChg"):
            self.assertEqual(rf.FACTOR_LIBRARY[fid]["kind"], "scalar_proxy")

    def test_tables_registered_and_empty(self):
        for key in NEW_BAND_MAPS:
            self.assertIn(key, rf.FACTOR_PARAM_KEYS)
            self.assertIn(key, rf.PARAMS_TEMPLATE)
            self.assertEqual(rf.PARAMS_TEMPLATE[key], {})

    def test_baked_params_json_symmetry(self):
        doc = json.loads(open(os.path.join(GW, "local_executor_params.json"),
                              encoding="utf-8").read())
        params = doc["params"]
        defs = params["factor_defs"]
        self.assertEqual(len(defs), 87)
        for fid in NEW_FACTORS:
            self.assertIn(fid, defs)
            self.assertEqual(defs[fid]["kind"], rf.FACTOR_LIBRARY[fid]["kind"])
            self.assertEqual(defs[fid]["input"], rf.FACTOR_LIBRARY[fid]["input"])
            self.assertEqual(defs[fid].get("band_map"),
                             rf.FACTOR_LIBRARY[fid].get("band_map"))
        for key in NEW_BAND_MAPS:
            if key == "fuyao_fin_bands":
                # FUYAO-STAGE3-BANDS: 8 financial bands approved (shadow-only).
                self.assertEqual(sorted(params[key].keys()), sorted(["RDRatio", "FCF", "FCFYield", "Accruals", "DebtRatioQ", "EquityMultiplier", "GrossMarginQ", "NetMarginQ"]))
            else:
                self.assertEqual(params[key], {})

    def test_band_map_routing_isolates_old_tables(self):
        base = dict(rf.PARAMS_TEMPLATE)
        # Old table has a band, dedicated table empty -> must abstain.
        p_old_only = dict(base)
        p_old_only["financial_bands"] = {
            "RDRatio": {"scale": 10.0}, "ROE": {"scale": 10.0}}
        p_old_only["scalar_bands"] = {"NoticeNeg": {"min": 1, "max": 2}}
        self.assertIsNone(rf.factor_input(
            p_old_only, {"fin_pit": {"rd_ratio": 2.0}}, "RDRatio"))
        self.assertIsNone(rf.factor_input(
            p_old_only, {"fuyao_news_neg": 1.0}, "NoticeNeg"))
        # New table filled -> score only through dedicated map.
        p_new = dict(base)
        p_new["fuyao_fin_bands"] = {"RDRatio": {"scale": 10.0}}
        p_new["fuyao_news_bands"] = {"NoticeNeg": {"min": 1, "max": 2}}
        got = rf.factor_input(p_new, {"fin_pit": {"rd_ratio": 2.0}}, "RDRatio")
        self.assertAlmostEqual(got["score"], 0.2)
        got = rf.factor_input(p_new, {"fuyao_news_neg": 1.0}, "NoticeNeg")
        self.assertEqual(got["score"], 1.0)
        # Old factor still reads old table byte-for-byte.
        old = rf.factor_input(p_old_only, {"fin_pit": {"roe": 5.0}}, "ROE")
        self.assertIsNotNone(old)

    def test_series_factor_requires_history(self):
        p = dict(rf.PARAMS_TEMPLATE)
        self.assertIsNone(rf.factor_input(
            p, {"fuyao_seal_rate_history": None}, "emo_seal_rate"))
        got = rf.factor_input(
            p, {"fuyao_seal_rate_history": [0.1, 0.2, 0.3]}, "emo_seal_rate")
        self.assertEqual(len(got["values"]), 3)


class PitFinancials(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="fuyao-fin-")
        self.addCleanup(self.tmp.cleanup)
        self.db = os.path.join(self.tmp.name, "trading.db")
        conn = sqlite3.connect(self.db)
        conn.executescript(FIN_SCHEMA)
        conn.commit()
        conn.close()
        self._old = pre.LOCAL_DB
        pre.LOCAL_DB = self.db
        self.addCleanup(lambda: setattr(pre, "LOCAL_DB", self._old))

    def _seed(self, report_ms, period="2026-09-30", close=10.0):
        conn = sqlite3.connect(self.db)
        conn.execute("DELETE FROM ths_fin_income")
        conn.execute("DELETE FROM ths_fin_balance")
        conn.execute("DELETE FROM ths_fin_cashflow")
        conn.execute("DELETE FROM daily")
        conn.executemany("INSERT INTO ths_fin_income VALUES (?,?,?,?,?,?,?)", [
            ("600004.SH", period, report_ms, 100.0, 60.0, 10.0, 20.0)])
        conn.executemany("INSERT INTO ths_fin_balance VALUES (?,?,?,?,?,?)", [
            ("600004.SH", period, report_ms, 500.0, 200.0, 250.0)])
        conn.executemany("INSERT INTO ths_fin_cashflow VALUES (?,?,?,?,?)", [
            ("600004.SH", period, report_ms, 30.0, 5.0)])
        conn.execute("INSERT INTO daily VALUES ('600004.SH','20261224',?)",
                     (close,))
        conn.commit()
        conn.close()

    def test_disabled_returns_empty(self):
        self._seed(_ms(2026, 10, 28))
        self.assertEqual(
            pre._fuyao_fin_pit("600004", "20261225",
                               {"fuyao_fin_enabled": False}, 1000.0, {}), {})

    def test_report_date_equal_to_period_end_is_not_visible(self):
        # report_date_ms equals period_end day -> cannot prove disclosure -> reject.
        self._seed(_ms(2026, 9, 30))
        self.assertEqual(
            pre._fuyao_fin_pit("600004", "20261225",
                               {"fuyao_fin_enabled": True}, 1000.0, {}), {})

    def test_future_disclosure_is_rejected(self):
        self._seed(_ms(2026, 12, 28))
        self.assertEqual(
            pre._fuyao_fin_pit("600004", "20261225",
                               {"fuyao_fin_enabled": True}, 1000.0, {}), {})

    def test_valid_pit_fields(self):
        self._seed(_ms(2026, 10, 28))
        out = pre._fuyao_fin_pit(
            "600004", "20261225", {"fuyao_fin_enabled": True}, 1000.0, {})
        self.assertEqual(out["fin_pit_day"], "20261028")
        self.assertEqual(out["fin_pit_src"], "fuyao_fin")
        self.assertAlmostEqual(out["rd_ratio"], 0.1, places=6)
        self.assertAlmostEqual(out["gross_margin_q"], 0.4, places=6)
        self.assertAlmostEqual(out["net_margin_q"], 0.2, places=6)
        self.assertAlmostEqual(out["debt_ratio"], 0.4, places=6)
        self.assertAlmostEqual(out["equity_multiplier"], 2.0, places=6)
        self.assertAlmostEqual(out["fcf"], 25.0, places=6)
        self.assertAlmostEqual(out["fcf_yield"], 0.0025, places=6)
        self.assertAlmostEqual(out["accruals"], -0.02, places=6)

    def test_missing_source_fields_not_fabricated(self):
        self._seed(_ms(2026, 10, 28))
        conn = sqlite3.connect(self.db)
        conn.execute("UPDATE ths_fin_income SET research_and_development_expenses=NULL, "
                     "operating_costs=NULL")
        conn.execute("UPDATE ths_fin_cashflow SET pay_fixed_assets_etc_cash=NULL")
        conn.commit()
        conn.close()
        out = pre._fuyao_fin_pit(
            "600004", "20261225", {"fuyao_fin_enabled": True}, 1000.0, {})
        self.assertNotIn("rd_ratio", out)
        self.assertNotIn("gross_margin_q", out)
        self.assertNotIn("fcf", out)
        self.assertNotIn("fcf_yield", out)
        self.assertIn("net_margin_q", out)


class NewsSnapshot(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="fuyao-news-")
        self.addCleanup(self.tmp.cleanup)
        self.db = os.path.join(self.tmp.name, "trading.db")
        conn = sqlite3.connect(self.db)
        conn.executescript(FIN_SCHEMA)
        conn.execute("INSERT INTO ths_stock_news_daily VALUES "
                     "('20261224','600004.SZ',2,3,1)")
        conn.execute("INSERT INTO ths_stock_news_daily VALUES "
                     "('20261226','600004.SZ',9,9,9)")  # future day excluded
        conn.commit()
        conn.close()
        self._old = pre.LOCAL_DB
        pre.LOCAL_DB = self.db
        self.addCleanup(lambda: setattr(pre, "LOCAL_DB", self._old))

    def test_off_and_zero_age_return_empty(self):
        self.assertEqual(
            pre.fetch_fuyao_news_snapshot("20261225", ["600004"],
                                          {"fuyao_news_enabled": False}), {})
        self.assertEqual(
            pre.fetch_fuyao_news_snapshot("20261225", ["600004"],
                                          {"fuyao_news_enabled": True,
                                           "fuyao_news_max_age_days": 0}), {})

    def test_fresh_snapshot_aggregates_fields(self):
        out = pre.fetch_fuyao_news_snapshot(
            "20261225", ["600004"],
            {"fuyao_news_enabled": True, "fuyao_news_max_age_days": 3})
        rec = out["600004"]
        self.assertEqual(rec["fuyao_news_count"], 5.0)
        self.assertEqual(rec["fuyao_news_neg"], 1.0)
        self.assertEqual(rec["fuyao_news_notice"], 2.0)
        self.assertEqual(rec["fuyao_news_day"], "20261224")

    def test_stale_snapshot_returns_empty(self):
        out = pre.fetch_fuyao_news_snapshot(
            "20261230", ["600004"],
            {"fuyao_news_enabled": True, "fuyao_news_max_age_days": 3})
        self.assertEqual(out, {})


class SharedRiskListFuyao(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="fuyao-risk-")
        self.addCleanup(self.tmp.cleanup)
        self.db = os.path.join(self.tmp.name, "live.db")
        conn = sqlite3.connect(self.db)
        conn.executescript(
            "CREATE TABLE ths_stock_news_risk (day TEXT, ts_code TEXT, "
            "abs_score REAL, src TEXT);")
        conn.commit()
        conn.close()
        self._old = (hr.HOTRELOAD_DB, hr.DATA_DIR, hr.BUILD_DIR)
        hr.HOTRELOAD_DB = self.db
        hr.DATA_DIR = self.tmp.name
        hr.BUILD_DIR = self.tmp.name
        self.addCleanup(self._restore)

    def _restore(self):
        hr.HOTRELOAD_DB, hr.DATA_DIR, hr.BUILD_DIR = self._old

    def _prev(self, **params):
        base = {"risk_list_dynamic": ["000001"],
                "risk_list_dynamic_day": "2026-12-25"}
        base.update(params)
        return {"params": base}

    def _run(self, static_params):
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            got = hr._shared_risk_list("20261225", self._prev(), static_params)
        return got, buf.getvalue()

    def test_off_keeps_old_list_byte_identical(self):
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO ths_stock_news_risk VALUES "
                     "('20261225','600519',0.9,'llm')")
        conn.commit()
        conn.close()
        got, text = self._run({"fuyao_news_risk_enabled": False,
                               "fuyao_news_risk_min_abs_score": 0.5})
        self.assertEqual(got[0], ["000001"])
        self.assertNotIn("FUYAO_RISK_ADDED", text)

    def test_enabled_threshold_adds_codes(self):
        conn = sqlite3.connect(self.db)
        conn.executemany("INSERT INTO ths_stock_news_risk VALUES (?,?,?,?)", [
            ("20261225", "600519", 0.9, "llm"),
            ("20261225", "300750.SZ", 0.7, "llm"),
            ("20261225", "000002", 0.2, "llm"),
            ("20261225", "600036", 1.0, "rule"),
        ])
        conn.commit()
        conn.close()
        got, text = self._run({"fuyao_news_risk_enabled": True,
                               "fuyao_news_risk_min_abs_score": 0.5})
        self.assertEqual(got[0], ["000001", "300750", "600519"])
        self.assertIn("FUYAO_RISK_ADDED n=2", text)

    def test_threshold_zero_disables_gate(self):
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO ths_stock_news_risk VALUES "
                     "('20261225','600519',0.9,'llm')")
        conn.commit()
        conn.close()
        got, _ = self._run({"fuyao_news_risk_enabled": True,
                            "fuyao_news_risk_min_abs_score": 0})
        self.assertEqual(got[0], ["000001"])


if __name__ == "__main__":
    unittest.main()
