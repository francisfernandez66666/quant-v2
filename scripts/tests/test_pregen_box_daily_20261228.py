# -*- coding: utf-8 -*-
# test_pregen_box_daily_20261228.py -- §DAILY-BARS-BOX cloud pregen reads
# box_daily_bars only (no hithink network path), source priority, status and
# main exit semantics.
import ast
import importlib.util
import json
import os
import sqlite3
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPTS = os.path.dirname(HERE)
REPO = os.path.dirname(SCRIPTS)
PRE_PATH = os.path.join(SCRIPTS, "pregen_carrier_factors_gz.py")


def _load(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


SCHEMA = (
    "CREATE TABLE box_daily_bars ("
    "ts_code TEXT NOT NULL, trade_date TEXT NOT NULL, basis TEXT NOT NULL,"
    " volume_unit TEXT NOT NULL, source TEXT NOT NULL,"
    " open REAL, high REAL, low REAL, close REAL, vol REAL, amount REAL,"
    " box_uid TEXT, updated_at TEXT,"
    " PRIMARY KEY (ts_code, basis, volume_unit, trade_date, source))"
)


def _make_db(path):
    conn = sqlite3.connect(path)
    conn.execute(SCHEMA)
    conn.commit()
    return conn


def _insert(conn, code, day, source="qmt", basis="front", volume_unit="share",
            o=10.0, h=10.5, l=9.5, c=10.2, v=12345.0, a=126000.0,
            updated="2026-12-22T08:00:00+08:00"):
    conn.execute(
        "INSERT OR REPLACE INTO box_daily_bars VALUES "
        "(?,?,?,?,?,?,?,?,?,?,?,?,?)",
        (code, day, basis, volume_unit, source, o, h, l, c, v, a, "u_test",
         updated))
    conn.commit()


def _bars(n=6, base=10.0):
    out = []
    for i in range(n):
        p = base + i * 0.1
        out.append({"date": "202612%02d" % (10 + i), "open": p,
                    "high": p + 0.5, "low": p - 0.5, "close": p + 0.2,
                    "volume": 1000.0 + i, "amount": 100000.0 + i,
                    "src": "qmt"})
    return out


class PregenBoxDailyTest(unittest.TestCase):
    def setUp(self):
        self.mod = _load(PRE_PATH, "pregen_box_daily_t")
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.db = os.path.join(self.tmp.name, "trading.db")
        self.conn = _make_db(self.db)
        self.addCleanup(self.conn.close)

    def _call(self, symbol="000521.SZ", day="20261222"):
        return self.mod.fetch_box_daily(symbol, day, db_path=self.db)

    def test_source_negative_locks_and_readonly_sql(self):
        src = open(PRE_PATH, encoding="utf-8").read()
        for token in ("10jqka.com.cn", "fetch_local_daily", "def fetch_klines("):
            self.assertNotIn(token, src)
        fn = src[src.index("def fetch_box_daily("):
                 src.index("def compute(")]
        for token in ("mode=ro", "basis='front'", "volume_unit='share'",
                      "trade_date<?", "WHEN 'qmt' THEN 0", "WHEN 'baostock' THEN 1",
                      "WHEN 'hithink' THEN 2",
                      "ORDER BY trade_date DESC"):
            self.assertIn(token, fn, token)
        # D9: hithink default off; baostock is the gap-fill source.
        self.assertIn(
            'os.environ.get("PREGEN_BOX_DAILY_ALLOW_HITHINK", "0")', fn)

    def test_qmt_rows_sorted_and_no_volume_multiplier(self):
        _insert(self.conn, "000521.SZ", "20261218", o=10.0, h=10.5,
                l=9.5, c=10.2, v=12345.0, a=126000.0)
        _insert(self.conn, "000521.SZ", "20261219", o=10.2, h=10.7,
                l=9.9, c=10.4, v=20000.0, a=208000.0)
        bars, data_day, err = self._call()
        self.assertEqual(err, "")
        self.assertEqual(data_day, "20261219")
        self.assertEqual([b["date"] for b in bars],
                         ["20261218", "20261219"])
        self.assertAlmostEqual(bars[0]["volume"], 12345.0)
        self.assertAlmostEqual(bars[0]["amount"], 126000.0)
        self.assertAlmostEqual(bars[0]["close"], 10.2)
        self.assertEqual(bars[0]["src"], "qmt")
        self.assertEqual(self.mod._bars_src_detail(bars), "qmt")
        # Future/equal trade_date never selected.
        _insert(self.conn, "000521.SZ", "20261222", source="qmt")
        bars2, data_day2, err2 = self._call(day="20261222")
        self.assertEqual(err2, "")
        self.assertEqual(data_day2, "20261219")
        self.assertEqual(len(bars2), 2)

    def test_same_day_qmt_priority_and_baostock_fallback(self):
        # D9: same day qmt beats baostock regardless of updated_at order.
        _insert(self.conn, "000521.SZ", "20261218", source="baostock",
                c=20.0, updated="2026-12-22T09:00:00+08:00")
        _insert(self.conn, "000521.SZ", "20261218", source="qmt",
                c=10.2, updated="2026-12-22T08:00:00+08:00")
        # A day only present via baostock fills the gap.
        _insert(self.conn, "000521.SZ", "20261217", source="baostock",
                c=9.9)
        bars, data_day, err = self._call()
        self.assertEqual(err, "")
        self.assertEqual([b["date"] for b in bars],
                         ["20261217", "20261218"])
        by_day = {b["date"]: b for b in bars}
        self.assertAlmostEqual(by_day["20261218"]["close"], 10.2)
        self.assertEqual(by_day["20261218"]["src"], "qmt")
        self.assertAlmostEqual(by_day["20261217"]["close"], 9.9)
        self.assertEqual(by_day["20261217"]["src"], "baostock")
        self.assertEqual(self.mod._bars_src_detail(bars), "mixed")
        # hithink-only symbol: default ignores hithink.
        _insert(self.conn, "600000.SH", "20261217", source="hithink")
        _insert(self.conn, "600000.SH", "20261218", source="hithink")
        old = os.environ.get("PREGEN_BOX_DAILY_ALLOW_HITHINK")
        try:
            os.environ.pop("PREGEN_BOX_DAILY_ALLOW_HITHINK", None)
            bars3, data_day3, err3 = self.mod.fetch_box_daily(
                "600000.SH", "20261222", db_path=self.db)
            self.assertEqual((bars3, data_day3, err3),
                             (None, None, "hithink_disabled"))
            os.environ["PREGEN_BOX_DAILY_ALLOW_HITHINK"] = "0"
            self.assertEqual(
                self.mod.fetch_box_daily("600000.SH", "20261222",
                                         db_path=self.db),
                (None, None, "hithink_disabled"))
            # Mixed symbol: default only qmt+baostock merge; hithink=1 rolls back.
            _insert(self.conn, "000002.SZ", "20261217", source="qmt")
            _insert(self.conn, "000002.SZ", "20261218", source="baostock")
            _insert(self.conn, "000002.SZ", "20261219", source="hithink")
            os.environ["PREGEN_BOX_DAILY_ALLOW_HITHINK"] = "1"
            b4, d4, e4 = self.mod.fetch_box_daily(
                "000002.SZ", "20261222", db_path=self.db)
            self.assertEqual(e4, "")
            self.assertEqual([x["date"] for x in b4],
                             ["20261217", "20261218", "20261219"])
            self.assertEqual([x["src"] for x in b4],
                             ["qmt", "baostock", "hithink"])
            os.environ["PREGEN_BOX_DAILY_ALLOW_HITHINK"] = "0"
            b5, d5, e5 = self.mod.fetch_box_daily(
                "000002.SZ", "20261222", db_path=self.db)
            self.assertEqual(e5, "")
            self.assertEqual([x["date"] for x in b5],
                             ["20261217", "20261218"])
            self.assertEqual([x["src"] for x in b5], ["qmt", "baostock"])
            _insert(self.conn, "000002.SZ", "20261219", source="qmt",
                    c=10.3)
            b6, d6, e6 = self.mod.fetch_box_daily(
                "000002.SZ", "20261222", db_path=self.db)
            self.assertEqual(e6, "")
            self.assertEqual([x["src"] for x in b6],
                             ["qmt", "baostock", "qmt"])
        finally:
            if old is None:
                os.environ.pop("PREGEN_BOX_DAILY_ALLOW_HITHINK", None)
            else:
                os.environ["PREGEN_BOX_DAILY_ALLOW_HITHINK"] = old

    def test_hithink_only_and_src_detail(self):
        _insert(self.conn, "600000.SH", "20261218", source="hithink")
        _insert(self.conn, "600000.SH", "20261219", source="hithink")
        old = os.environ.get("PREGEN_BOX_DAILY_ALLOW_HITHINK")
        try:
            os.environ["PREGEN_BOX_DAILY_ALLOW_HITHINK"] = "1"
            bars, data_day, err = self.mod.fetch_box_daily(
                "600000.SH", "20261222", db_path=self.db)
            self.assertEqual(err, "")
            self.assertEqual(data_day, "20261219")
            self.assertEqual(self.mod._bars_src_detail(bars), "hithink")
        finally:
            if old is None:
                os.environ.pop("PREGEN_BOX_DAILY_ALLOW_HITHINK", None)
            else:
                os.environ["PREGEN_BOX_DAILY_ALLOW_HITHINK"] = old
        self.assertEqual(self.mod._bars_src_detail([]), "mixed")
        self.assertEqual(self.mod._bars_src_detail(
            [{"src": "qmt"}]), "qmt")
        self.assertEqual(self.mod._bars_src_detail(
            [{"src": "baostock"}]), "baostock")
        self.assertEqual(self.mod._bars_src_detail(
            [{"src": "baostock"}, {"src": "qmt"}]), "mixed")

    def test_errors_empty_mismatch_stale_and_insufficient(self):
        # Missing db file / missing table -> db_error.
        self.assertEqual(self.mod.fetch_box_daily(
            "000521.SZ", "20261222",
            db_path=os.path.join(self.tmp.name, "nope.db")),
            (None, None, "db_error"))
        other = os.path.join(self.tmp.name, "empty.db")
        sqlite3.connect(other).close()
        self.assertEqual(self.mod.fetch_box_daily(
            "000521.SZ", "20261222", db_path=other),
            (None, None, "db_error"))
        # Empty table -> box_empty.
        self.assertEqual(self._call(), (None, None, "box_empty"))
        # Wrong basis / volume unit only -> basis_mismatch.
        _insert(self.conn, "000521.SZ", "20261218", basis="back")
        _insert(self.conn, "000521.SZ", "20261219", volume_unit="lot")
        self.assertEqual(self._call(), (None, None, "basis_mismatch"))
        # Rows in the right shape: single row -> insufficient.
        _insert(self.conn, "000001.SZ", "20261221")
        self.assertEqual(self.mod.fetch_box_daily(
            "000001.SZ", "20261222", db_path=self.db),
            (None, None, "insufficient"))
        # Stale: latest bar older than 7 days (default max age).
        _insert(self.conn, "000003.SZ", "20261201")
        _insert(self.conn, "000003.SZ", "20261202")
        self.assertEqual(self.mod.fetch_box_daily(
            "000003.SZ", "20261222", db_path=self.db),
            (None, None, "stale"))
        old = os.environ.get("PREGEN_BOX_DAILY_MAX_AGE_DAYS")
        try:
            os.environ["PREGEN_BOX_DAILY_MAX_AGE_DAYS"] = "30"
            bars, data_day, err = self.mod.fetch_box_daily(
                "000003.SZ", "20261222", db_path=self.db)
            self.assertEqual(err, "")
            self.assertEqual(data_day, "20261202")
            self.assertEqual(len(bars), 2)
            os.environ["PREGEN_BOX_DAILY_MAX_AGE_DAYS"] = "bad"
            self.assertEqual(self.mod.fetch_box_daily(
                "000003.SZ", "20261222", db_path=self.db),
                (None, None, "stale"))
        finally:
            if old is None:
                os.environ.pop("PREGEN_BOX_DAILY_MAX_AGE_DAYS", None)
            else:
                os.environ["PREGEN_BOX_DAILY_MAX_AGE_DAYS"] = old
        # Default max age constant is 7 days: 20261215 with day 20261222 -> 7 ok
        _insert(self.conn, "000004.SZ", "20261214")
        _insert(self.conn, "000004.SZ", "20261215")
        self.assertEqual(self.mod.fetch_box_daily(
            "000004.SZ", "20261222", db_path=self.db)[2], "")

    def test_bars_src_detail_and_bars_seq_unchanged(self):
        bars = _bars(6)
        for b in bars:
            b["src"] = "qmt"
        seq = self.mod.bars_seq(bars)
        self.assertIsNotNone(seq)
        self.assertEqual(seq["n"], 6)
        self.assertEqual(seq["scale"], self.mod.SERIES_PRICE_SCALE)
        self.assertEqual(seq["d0"], 20261210)
        self.assertEqual(len(seq["rows"]), 6)
        self.assertEqual(seq["rows"][0][0],
                         int(round(bars[0]["high"] * self.mod.SERIES_PRICE_SCALE)))
        self.assertIsNone(self.mod.bars_seq(bars[:4]))

    def test_write_status_new_fields_coverage_and_old_keys(self):
        build = os.path.join(self.tmp.name, "build")
        os.makedirs(os.path.join(build, "qmt_gateway"))
        old_build = self.mod.BUILD_DIR
        self.mod.BUILD_DIR = build
        self.addCleanup(setattr, self.mod, "BUILD_DIR", old_build)
        status, coverage = self.mod._write_status(
            "20261222", 4, 2, 2, 1, 1, 1, False, holdings=3,
            not_in_symbols=1, reason="low_box_daily_coverage",
            fail_kinds={"box_empty": 1},
            src_counts={"qmt": 1, "mixed": 1, "hithink": 0})
        self.assertEqual(coverage, 50)
        self.assertEqual(status["coverage"], 50)
        path = os.path.join(build, "qmt_gateway", "precalc_status.json")
        doc = json.load(open(path, encoding="utf-8"))
        for key in ("day", "codes", "ok", "fail", "coverage", "consec_fail",
                    "recovered", "holdings", "not_in_symbols", "last_attempt",
                    "bar_ok", "bake_only", "reason", "fail_kinds",
                    "bar_qmt", "bar_baostock", "bar_mixed", "bar_hithink"):
            self.assertIn(key, doc, key)
        self.assertEqual(doc["day"], "20261222")
        self.assertEqual(doc["codes"], 4)
        self.assertEqual(doc["ok"], 2)
        self.assertEqual(doc["fail"], 1)
        self.assertEqual(doc["coverage"], 50)
        self.assertEqual(doc["consec_fail"], 1)
        self.assertFalse(doc["recovered"])
        self.assertEqual(doc["holdings"], 3)
        self.assertEqual(doc["not_in_symbols"], 1)
        self.assertEqual(doc["bar_ok"], 2)
        self.assertEqual(doc["bake_only"], 1)
        self.assertEqual(doc["reason"], "low_box_daily_coverage")
        self.assertEqual(doc["fail_kinds"], {"box_empty": 1})
        self.assertEqual(doc["bar_qmt"], 1)
        self.assertEqual(doc["bar_baostock"], 0)
        self.assertEqual(doc["bar_mixed"], 1)
        self.assertEqual(doc["bar_hithink"], 0)
        self.assertTrue(doc["last_attempt"].endswith("+08:00"))
        # D9: baostock bucket is counted independently; coverage formula unchanged.
        status_bs, cov_bs = self.mod._write_status(
            "20261222", 4, 3, 3, 0, 0, 2, False,
            src_counts={"qmt": 1, "mixed": 1, "baostock": 2, "hithink": 0})
        self.assertEqual(cov_bs, 75)
        self.assertEqual(status_bs["bar_qmt"], 1)
        self.assertEqual(status_bs["bar_baostock"], 2)
        self.assertEqual(status_bs["bar_mixed"], 1)
        self.assertEqual(status_bs["bar_hithink"], 0)
        # Defaults: coverage counts bar_ok only; zero symbols never divides by 0.
        status2, cov2 = self.mod._write_status(
            "20261222", 0, 0, 0, 0, 0, 0, False)
        self.assertEqual(cov2, 0)
        self.assertEqual(status2["coverage"], 0)
        self.assertEqual(status2["reason"], "")
        self.assertEqual(status2["bar_qmt"], 0)
        self.assertEqual(status2["bar_baostock"], 0)
        # Static locks: status/output token present; coverage gate untouched.
        src = open(PRE_PATH, encoding="utf-8").read()
        self.assertIn("bar_baostock", src)
        self.assertIn("PREGEN_SHARED_MIN_COVERAGE", src)
        self.assertIn("def coverage_gate_reason(", src)

    def test_coverage_threshold_env_single_source(self):
        mod = self.mod
        hot = _load(os.path.join(SCRIPTS, "carrier_hot_reload_gz.py"),
                    "hot_threshold_t")
        self.assertEqual(mod.PREGEN_SHARED_MIN_COVERAGE, 50)
        self.assertEqual(mod.PREGEN_SHARED_MIN_COVERAGE,
                         hot.PREGEN_SHARED_MIN_COVERAGE)
        src = open(PRE_PATH, encoding="utf-8").read()
        self.assertNotIn("50 * max(1, len(symbols))", src)
        self.assertEqual(mod.coverage_gate_reason(80, 1456, 5), "")
        self.assertEqual(mod.coverage_gate_reason(728, 1456, 50), "")
        self.assertEqual(mod.coverage_gate_reason(727, 1456, 50),
                         "low_box_daily_coverage")
        self.assertEqual(mod.coverage_gate_reason(1, 1456, 50),
                         "low_box_daily_coverage")
        self.assertEqual(mod.coverage_gate_reason(0, 1456, 5), "no_box_daily")
        old = mod.PREGEN_SHARED_MIN_COVERAGE
        try:
            mod.PREGEN_SHARED_MIN_COVERAGE = 5
            self.assertEqual(mod.coverage_gate_reason(80, 1456), "")
        finally:
            mod.PREGEN_SHARED_MIN_COVERAGE = old

    def test_main_has_no_sleep(self):
        src = open(PRE_PATH, encoding="utf-8").read()
        tree = ast.parse(src)
        for node in tree.body:
            if isinstance(node, ast.FunctionDef) and node.name == "main":
                for sub in ast.walk(node):
                    if isinstance(sub, ast.Call) and isinstance(sub.func, ast.Attribute):
                        self.assertNotEqual((getattr(sub.func.value, "id", ""),
                                             sub.func.attr), ("time", "sleep"))


class PregenMainExitTest(unittest.TestCase):
    def setUp(self):
        self.mod = _load(PRE_PATH, "pregen_box_main_t")
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        root = self.tmp.name
        self.build = os.path.join(root, "build")
        os.makedirs(os.path.join(self.build, "qmt_gateway"))
        self.db = os.path.join(root, "trading.db")
        self.conn = _make_db(self.db)
        self.addCleanup(self.conn.close)
        self.saved = {
            "BUILD_DIR": self.mod.BUILD_DIR,
            "PARAMS_PATH": self.mod.PARAMS_PATH,
            "OUT_PATH": self.mod.OUT_PATH,
            "LOCAL_DB": self.mod.LOCAL_DB,
            "LIVE_DB": self.mod.LIVE_DB,
            "DATA_DIR": self.mod.DATA_DIR,
            "ALL_ACCOUNTS": self.mod.ALL_ACCOUNTS,
        }
        self.mod.BUILD_DIR = self.build
        self.mod.PARAMS_PATH = os.path.join(
            self.build, "qmt_gateway", "local_executor_params.json")
        self.mod.OUT_PATH = os.path.join(
            self.build, "qmt_gateway", "local_executor_precalc.json")
        self.mod.LOCAL_DB = self.db
        self.mod.LIVE_DB = os.path.join(root, "live.db")
        self.mod.DATA_DIR = os.path.join(root, "data")
        self.mod.ALL_ACCOUNTS = False
        self.addCleanup(self._restore)
        self.old_argv = list(sys.argv)
        self.addCleanup(setattr, sys, "argv", self.old_argv)
        sys.argv = ["pregen_carrier_factors_gz.py"]
        old_venv = os.environ.get("QUANT_VENV_PY")
        os.environ["QUANT_VENV_PY"] = os.path.join(root, "no-such-python")
        self.addCleanup(self._restore_env, "QUANT_VENV_PY", old_venv)

    def _restore(self):
        for key, val in self.saved.items():
            setattr(self.mod, key, val)

    @staticmethod
    def _restore_env(key, old):
        if old is None:
            os.environ.pop(key, None)
        else:
            os.environ[key] = old

    def _params(self, symbols):
        with open(self.mod.PARAMS_PATH, "w", encoding="utf-8") as fh:
            json.dump({"params": {"symbols": symbols}}, fh)

    def _patch(self, **overrides):
        defaults = {
            "_all_account_uids": lambda: [],
            "_union_symbols": lambda params, uids: list(params.get("symbols") or []),
            "_held_codes_from_live_db": lambda uids=None: [],
            "fetch_lu_boards": lambda day: {},
            "parse_leader_set": lambda rows: set(),
            "fetch_sector_drop_map": lambda day: {},
            "fetch_industry_map": lambda: {},
            "fetch_market_history": lambda day: {},
            "fetch_float_shares": lambda symbols: {},
            "fetch_listed_days": lambda day: {},
            "fetch_listed_days_fuyao": lambda day, params: {},
            "load_sector_map": lambda: ({}, ""),
            "fetch_sector_flow_map": lambda day: {},
            "bake_bakeables": lambda *a, **k: {},
            "_q": lambda *a, **k: [],
            "_notify": lambda *a, **k: None,
            "fetch_box_daily": lambda symbol, day: (None, None, "box_empty"),
        }
        defaults.update(overrides)
        for name, fn in defaults.items():
            setattr(self.mod, name, fn)

    def test_no_symbols_returns_2(self):
        self._params([])
        self._patch()
        self.assertEqual(self.mod.main(), 2)

    def test_all_failed_returns_3(self):
        self._params(["000521.SZ"])
        self._patch()
        self.assertEqual(self.mod.main(), 3)
        status = json.load(open(os.path.join(
            self.build, "qmt_gateway", "precalc_status.json"),
            encoding="utf-8"))
        self.assertEqual(status["bar_ok"], 0)
        self.assertEqual(status["coverage"], 0)
        self.assertEqual(status["reason"], "no_box_daily")
        self.assertEqual(status["bar_qmt"], 0)
        self.assertEqual(status["bar_baostock"], 0)
        self.assertEqual(status["bar_hithink"], 0)
        self.assertEqual(status["bar_mixed"], 0)
        self.assertEqual(status["fail_kinds"], {"box_empty": 1})
        self.assertEqual(status["consec_fail"], 1)
        out = json.load(open(self.mod.OUT_PATH, encoding="utf-8"))
        self.assertEqual(out["precalc"], {})

    def test_success_and_low_coverage_reason(self):
        self._params(["000521.SZ"])
        self._patch(fetch_box_daily=lambda symbol, day: (
            _bars(6), "20261215", ""))
        self.assertEqual(self.mod.main(), 0)
        status = json.load(open(os.path.join(
            self.build, "qmt_gateway", "precalc_status.json"),
            encoding="utf-8"))
        self.assertEqual(status["bar_ok"], 1)
        self.assertEqual(status["coverage"], 100)
        self.assertEqual(status["reason"], "")
        self.assertEqual(status["bar_qmt"], 1)
        self.assertEqual(status["bar_baostock"], 0)
        out = json.load(open(self.mod.OUT_PATH, encoding="utf-8"))
        fact = out["precalc"]["000521.SZ"]
        self.assertEqual(fact["src"], "box")
        self.assertEqual(fact["src_detail"], "qmt")
        # baostock-only bars land in the baostock bucket.
        bs_bars = _bars(6)
        for b in bs_bars:
            b["src"] = "baostock"
        self._patch(fetch_box_daily=lambda symbol, day: (
            bs_bars, "20261215", ""))
        self.assertEqual(self.mod.main(), 0)
        status_bs = json.load(open(os.path.join(
            self.build, "qmt_gateway", "precalc_status.json"),
            encoding="utf-8"))
        self.assertEqual(status_bs["bar_baostock"], 1)
        self.assertEqual(status_bs["bar_qmt"], 0)
        out_bs = json.load(open(self.mod.OUT_PATH, encoding="utf-8"))
        self.assertEqual(out_bs["precalc"]["000521.SZ"]["src_detail"],
                         "baostock")
        # Restore qmt fetch for the remaining low-coverage case.
        self._patch(fetch_box_daily=lambda symbol, day: (
            _bars(6), "20261215", ""))
        self.assertEqual(fact["data_day"], "20261215")
        self.assertEqual(fact["basis"], "front")
        self.assertEqual(fact["volume_unit"], "share")
        self.assertIn("prev_close", fact)
        # 1 of 3 symbols bar_ok -> coverage 33 < 50 -> failed_run but rc=0.
        self._params(["000521.SZ", "600000.SH", "000002.SZ"])

        def split_fetch(symbol, day):
            if symbol == "000521.SZ":
                return _bars(2), "20261215", ""
            return None, None, "box_empty"

        self._patch(fetch_box_daily=split_fetch)
        self.assertEqual(self.mod.main(), 0)
        status2 = json.load(open(os.path.join(
            self.build, "qmt_gateway", "precalc_status.json"),
            encoding="utf-8"))
        self.assertEqual(status2["bar_ok"], 1)
        self.assertEqual(status2["coverage"], 33)
        self.assertEqual(status2["reason"], "low_box_daily_coverage")
        self.assertEqual(status2["fail_kinds"], {"box_empty": 2})
        self.assertEqual(status2["consec_fail"], 1)


if __name__ == "__main__":
    unittest.main()
