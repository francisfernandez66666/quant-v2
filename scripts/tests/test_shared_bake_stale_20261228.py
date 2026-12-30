# -*- coding: utf-8 -*-
# test_shared_bake_stale_20261228.py -- §DAILY-K-BOX C7/C8/C5:
# precalc_quality_stale branches, bake_shared stale=abstain (never die),
# HOTRELOAD_DATARETRY token lock, retry backoff, ensure_precalc_ready,
# bake_daily_bars_need cache/failure, 7-segment order, runtime key split,
# shared_runtime_digest daily branch, fixed UTC+8 date helpers.
import contextlib
import datetime
import importlib.util
import io
import json
import os
import sqlite3
import stat
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPTS = os.path.dirname(HERE)
REPO = os.path.dirname(SCRIPTS)
HOT_PATH = os.path.join(SCRIPTS, "carrier_hot_reload_gz.py")
FAN_PATH = os.path.join(SCRIPTS, "carrier_bake_fanout_gz.py")
PRE_PATH = os.path.join(SCRIPTS, "pregen_carrier_factors_gz.py")
BEIJING = datetime.timezone(datetime.timedelta(hours=8))


def _load(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _bj_today():
    return datetime.datetime.now(BEIJING).strftime("%Y%m%d")


def _bj_today_dash():
    return datetime.datetime.now(BEIJING).strftime("%Y-%m-%d")


def _write_status(base, doc):
    qg = os.path.join(base, "qmt_gateway")
    os.makedirs(qg, exist_ok=True)
    with open(os.path.join(qg, "precalc_status.json"), "w",
              encoding="utf-8") as fh:
        json.dump(doc, fh)
    return os.path.join(qg, "precalc_status.json")


class PrecalcQualityStaleTest(unittest.TestCase):
    def setUp(self):
        self.mod = _load(HOT_PATH, "hot_stale_t")
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.main_build = os.path.join(self.tmp.name, "main")
        self.build = os.path.join(self.tmp.name, "build")
        os.makedirs(self.main_build)
        os.makedirs(self.build)
        self.mod.MAIN_BUILD_DIR = self.main_build
        self.mod.BUILD_DIR = self.build
        self.day = "20261222"
        self.good_meta = {"day": self.day}
        self.good_map = {"600000.SH": {"prev_close": 9.9}}

    def _status(self, **kw):
        doc = {"day": self.day, "bar_ok": 2, "coverage": 80, "reason": ""}
        doc.update(kw)
        return _write_status(self.build, doc)

    def test_day_or_empty_branches(self):
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta, {}),
            "day_or_empty")
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta, None),
            "day_or_empty")
        self.assertEqual(
            self.mod.precalc_quality_stale(
                self.day, {"day": "20261221"}, self.good_map),
            "day_or_empty")
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, {}, self.good_map),
            "day_or_empty")

    def test_status_day_mismatch(self):
        self._status(day="20261221")
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta,
                                           self.good_map),
            "status_day")
        # Missing status file also has day "" -> status_day.
        os.remove(os.path.join(self.build, "qmt_gateway",
                               "precalc_status.json"))
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta,
                                           self.good_map),
            "status_day")

    def test_low_coverage_counts_bar_ok_only(self):
        # Legacy "ok" present but bar_ok absent must not count.
        self._status(bar_ok=0, ok=9, coverage=100)
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta,
                                           self.good_map),
            "low_coverage")
        self._status(bar_ok=1, coverage=49)
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta,
                                           self.good_map),
            "low_coverage")
        self._status(bar_ok="bad", coverage=100)
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta,
                                           self.good_map),
            "low_coverage")
        self._status(bar_ok=1, coverage=50)
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta,
                                           self.good_map), "")

    def test_min_coverage_threshold_override(self):
        self.assertEqual(self.mod.PREGEN_SHARED_MIN_COVERAGE,
                         int(os.environ.get("PREGEN_SHARED_MIN_COVERAGE", "50")))
        self._status(bar_ok=1, coverage=60)
        old = self.mod.PREGEN_SHARED_MIN_COVERAGE
        try:
            self.assertEqual(
                self.mod.precalc_quality_stale(self.day, self.good_meta,
                                               self.good_map), "")
            self.mod.PREGEN_SHARED_MIN_COVERAGE = 80
            self.assertEqual(
                self.mod.precalc_quality_stale(self.day, self.good_meta,
                                               self.good_map),
                "low_coverage")
        finally:
            self.mod.PREGEN_SHARED_MIN_COVERAGE = old
        src = open(HOT_PATH, encoding="utf-8").read()
        self.assertIn('PREGEN_SHARED_MIN_COVERAGE = int(', src)
        self.assertIn('os.environ.get("PREGEN_SHARED_MIN_COVERAGE", "50")', src)

    def test_reason_and_all_absent_and_ok(self):
        self._status(bar_ok=1, coverage=100, reason="low_box_daily_coverage")
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta,
                                           self.good_map),
            "reason_low_box_daily_coverage")
        self._status(bar_ok=1, coverage=100, reason="")
        self.assertEqual(
            self.mod.precalc_quality_stale(
                self.day, self.good_meta,
                {"600000.SH": {"ma_ref": 1.0}}),
            "all_absent")
        self.assertEqual(
            self.mod.precalc_quality_stale(
                self.day, self.good_meta,
                {"600000.SH": {"bars_seq": {"n": 5}}}), "")
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta,
                                           self.good_map), "")

    def test_status_path_prefers_main_build_then_falls_back(self):
        _write_status(self.build, {"day": self.day, "bar_ok": 1,
                                   "coverage": 100, "reason": ""})
        self.assertEqual(
            self.mod._precalc_status_path(),
            os.path.join(self.build, "qmt_gateway", "precalc_status.json"))
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta,
                                           self.good_map), "")
        # MAIN_BUILD_DIR copy wins when present.
        _write_status(self.main_build, {"day": self.day, "bar_ok": 0,
                                        "coverage": 0,
                                        "reason": "no_box_daily"})
        self.assertEqual(
            self.mod._precalc_status_path(),
            os.path.join(self.main_build, "qmt_gateway", "precalc_status.json"))
        self.assertEqual(
            self.mod.precalc_quality_stale(self.day, self.good_meta,
                                           self.good_map),
            "low_coverage")


class BakeSharedStaleTest(unittest.TestCase):
    def setUp(self):
        self.mod = _load(HOT_PATH, "hot_bake_stale_t")
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        root = self.tmp.name
        self.data = os.path.join(root, "data")
        self.build = os.path.join(root, "build")
        self.shared = os.path.join(root, "carrier_shared")
        os.makedirs(self.data)
        os.makedirs(os.path.join(self.build, "qmt_gateway"))
        os.makedirs(self.shared)
        self.mod.DATA_DIR = self.data
        self.mod.BUILD_DIR = self.build
        self.mod.MAIN_BUILD_DIR = self.build
        self.mod.SHARED_DIR = self.shared
        self.mod.SHARED_DOC_PATH = os.path.join(
            self.shared, "carrier_shared.json")
        self.mod.SHARED_LOCK_PATH = os.path.join(self.shared, "shared.lock")
        self.mod.SIDE_POLICY_LATEST = os.path.join(root, "latest.json")
        self.mod.SIDE_POLICY_REQ = os.path.join(root, "req.json")
        self.today = _bj_today()
        self.today_dash = _bj_today_dash()

    def _base_patches(self, order=None):
        hr = self.mod
        hr.load_sector_map = lambda: ({"day": self.today, "count": 1},
                                      {"600000": "bank"})
        hr.bake_sector_trend = lambda *a, **k: (
            self.today, {"bank": {"state": "offense"}})
        hr.bake_flow_snapshot = lambda current=None: (
            {"day": self.today, "baked_at": 100.0}, True)
        hr._shared_risk_list = lambda day, prev, static_params=None: (
            ["000001"], self.today_dash, True)
        hr._shared_t_macro_market = lambda day, flow_snapshot=None: (
            {"index_change_pct": 0.2})
        hr.runtime_side_policy_enabled = lambda: True

        def _vwap(day):
            if order is not None:
                order.append("vwap")
            return {"day": self.today, "curves": {}}

        def _minute(day, codes=None, now=None):
            if order is not None:
                order.append("minute")
            return {"day": self.today, "items": [], "max_codes": 0}

        def _daily(day, codes=None, now=None):
            if order is not None:
                order.append("daily")
            return {"day": self.today, "basis": "front",
                    "volume_unit": "share", "items": []}

        def _merge(cur, latest, req, now):
            if order is not None:
                order.append("side")
            return {"enabled": True, "day": self.today}

        hr.bake_vwap_pullback_curves = _vwap
        hr.bake_minute_bars_need = _minute
        hr.bake_daily_bars_need = _daily
        hr.merge_side_policy = _merge

    def test_bake_shared_source_negative_and_positive_locks(self):
        src = open(HOT_PATH, encoding="utf-8").read()
        start = src.index("def bake_shared(")
        end = src.index("\ndef ", start + 10)
        body = src[start:end]
        self.assertNotIn('die("shared_precalc_stale', body)
        self.assertNotIn('die("shared_sector_stale', body)
        for token in (
                'die("shared_precalc_failed:',
                'die("shared_sector_failed:',
                'die("shared_sector_map_failed:',
                'die("shared_flow_failed:',
                'die("shared_risklist_failed:',
                'die("shared_tmacro_failed:',
                'die("shared_side_failed:',
                'HOTRELOAD_SHARED_PRECAL_STALE',
                'HOTRELOAD_SHARED_SECTOR_MAP_STALE',
                'HOTRELOAD_SHARED_SECTOR_STALE',
                'HOTRELOAD_SHARED_FLOW_STALE',
                'params["precalc"] = {}',
                'params["sector_state"] = {}',
                'params["sector_state_map"] = params["sector_map"]'):
            self.assertIn(token, body, token)
        # No astimezone anywhere in the three scripts.
        for path in (HOT_PATH, FAN_PATH, PRE_PATH):
            self.assertEqual(
                open(path, encoding="utf-8").read().count("astimezone("), 0,
                path)

    def test_bake_shared_stale_precalc_and_sector_abstain(self):
        hr = self.mod
        _write_status(self.build, {"day": self.today, "bar_ok": 1,
                                   "coverage": 30, "reason": ""})
        hr.load_precalc = lambda: ({"day": self.today, "count": 1},
                                   {"600000.SH": {"prev_close": 9.9}})
        hr.load_sector_map = lambda: ({"day": "20261211", "count": 1},
                                      {"600000": "bank"})
        hr.bake_sector_trend = lambda *a, **k: (
            "20261211", {"bank": {"state": "offense"}})
        hr.bake_flow_snapshot = lambda current=None: (
            {"day": "20261201", "baked_at": 100.0}, True)
        hr._shared_risk_list = lambda day, prev, static_params=None: (
            ["000001"], self.today_dash, True)
        hr._shared_t_macro_market = lambda day, flow_snapshot=None: (
            {"index_change_pct": 0.2})
        hr.bake_vwap_pullback_curves = lambda day: {}
        hr.bake_minute_bars_need = lambda day, codes=None, now=None: {}
        hr.bake_daily_bars_need = lambda day, codes=None, now=None: {}
        hr.merge_side_policy = lambda cur, latest, req, now: {
            "enabled": True, "day": self.today}
        hr.runtime_side_policy_enabled = lambda: True
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            rc = hr.bake_shared()
        self.assertEqual(rc, 0)
        out = buf.getvalue()
        self.assertIn("HOTRELOAD_SHARED_PRECAL_STALE", out)
        self.assertIn("HOTRELOAD_SHARED_SECTOR_MAP_STALE", out)
        self.assertIn("HOTRELOAD_SHARED_SECTOR_STALE", out)
        self.assertIn("HOTRELOAD_SHARED_FLOW_STALE", out)
        doc = json.load(open(hr.SHARED_DOC_PATH, encoding="utf-8"))
        params = doc["params"]
        self.assertEqual(params["precalc"], {})
        self.assertEqual(params["sector_map"], {})
        self.assertEqual(params["sector_state"], {})
        self.assertEqual(params["sector_state_map"], {})
        self.assertEqual(params["flow_snapshot"]["day"], "20261201")
        self.assertTrue(doc["precalc_meta"].get("stale"))
        self.assertEqual(doc["precalc_meta"].get("reason"), "low_coverage")
        self.assertTrue(doc["built_at"].endswith("+08:00"))

    def test_shared_bake_seven_segment_order(self):
        hr = self.mod
        _write_status(self.build, {"day": self.today, "bar_ok": 1,
                                   "coverage": 100, "reason": ""})
        hr.load_precalc = lambda: ({"day": self.today, "count": 1},
                                   {"600000.SH": {"prev_close": 9.9}})
        order = []
        self._base_patches(order)

        def _flow(current=None):
            order.append("flow")
            return {"day": self.today, "baked_at": 100.0}, True

        hr.bake_flow_snapshot = _flow
        base_risk = hr._shared_risk_list
        base_macro = hr._shared_t_macro_market

        def _risk(day, prev, static_params=None):
            order.append("risk")
            return base_risk(day, prev, static_params)

        def _macro(day, flow_snapshot=None):
            order.append("t_macro")
            return base_macro(day, flow_snapshot)

        hr._shared_risk_list = _risk
        hr._shared_t_macro_market = _macro
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            rc = hr.bake_shared()
        self.assertEqual(rc, 0)
        self.assertEqual(order,
                         ["flow", "risk", "t_macro", "vwap", "minute",
                          "daily", "side"])
        doc = json.load(open(hr.SHARED_DOC_PATH, encoding="utf-8"))
        self.assertEqual(doc["params"]["precalc"],
                         {"600000.SH": {"prev_close": 9.9}})
        self.assertIn("daily_bars_need", doc["params"])
        self.assertIn("minute_bars_need", doc["params"])


class RetryAndPregenReadyTest(unittest.TestCase):
    def setUp(self):
        self.mod = _load(HOT_PATH, "hot_retry_t")
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.build = os.path.join(self.tmp.name, "build")
        os.makedirs(os.path.join(self.build, "qmt_gateway"))
        self.mod.BUILD_DIR = self.build
        self.mod.MAIN_BUILD_DIR = self.build
        self.day = "20261222"

    def test_dataretry_token_count_and_backoff_sequence(self):
        src = open(HOT_PATH, encoding="utf-8").read()
        self.assertEqual(src.count("HOTRELOAD_DATARETRY"), 2)
        self.assertIn("HOTRELOAD_DATARETRY rc=", src)
        self.assertIn("HOTRELOAD_DATARETRY_FAIL", src)
        # Backoff env name is string-concatenated so it does not add a third
        # literal HOTRELOAD_DATARETRY token.
        self.assertIn('"HOTRELOAD_" "DATARETRY" "_BACKOFF"', src)
        key = "HOTRELOAD_" + "DATARETRY" + "_BACKOFF"
        old = os.environ.pop(key, None)
        try:
            self.assertEqual(self.mod._pregen_retry_backoff_secs(),
                             [120.0, 300.0, 600.0, 1800.0, 3600.0])
            os.environ[key] = "10,9999,bad,0,300"
            self.assertEqual(self.mod._pregen_retry_backoff_secs(),
                             [10.0, 3600.0, 300.0])
            os.environ[key] = "bad,0,-5"
            self.assertEqual(self.mod._pregen_retry_backoff_secs(),
                             [120.0, 300.0, 600.0, 1800.0, 3600.0])
        finally:
            if old is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = old

    def test_ensure_precalc_ready_runs_pregen_and_rechecks(self):
        from unittest import mock
        hr = self.mod
        calls = []
        state = {"meta": {"day": self.day}, "map": {}}

        def _load():
            return state["meta"], state["map"]

        def _run(argv, **kw):
            calls.append((argv, kw))
            state["meta"] = {"day": self.day, "count": 1}
            state["map"] = {"600000.SH": {"prev_close": 9.9}}
            _write_status(self.build, {"day": self.day, "bar_ok": 1,
                                       "coverage": 100, "reason": ""})

            class R:
                returncode = 0
                stdout = ""
                stderr = ""
            return R()

        hr.load_precalc = _load
        _write_status(self.build, {"day": self.day, "bar_ok": 1,
                                   "coverage": 100, "reason": ""})
        # Stale (map empty) + allow_run=False -> no subprocess.
        self.assertFalse(hr.ensure_precalc_ready(self.day, allow_run=False))
        self.assertEqual(calls, [])
        key = "HOTRELOAD_PREGEN_TIMEOUT_SEC"
        old = os.environ.get(key)
        os.environ[key] = "123"
        try:
            with mock.patch.object(hr.subprocess, "run", _run):
                buf = io.StringIO()
                with contextlib.redirect_stdout(buf):
                    ok = hr.ensure_precalc_ready(self.day)
        finally:
            if old is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = old
        self.assertTrue(ok)
        self.assertIn("HOTRELOAD_PRECAL_ENSURE_OK day=%s" % self.day,
                      buf.getvalue())
        self.assertEqual(len(calls), 1)
        argv, kw = calls[0]
        self.assertEqual(argv, ["python3", "scripts/pregen_carrier_factors_gz.py",
                                "--all-accounts"])
        self.assertEqual(kw["cwd"], self.build)
        self.assertEqual(kw["timeout"], 123.0)
        self.assertEqual(kw["capture_output"], True)
        self.assertEqual(kw["text"], True)

    def test_ensure_precalc_ready_failure_paths(self):
        from unittest import mock
        hr = self.mod
        hr.load_precalc = lambda: ({"day": self.day}, {})
        _write_status(self.build, {"day": self.day, "bar_ok": 1,
                                   "coverage": 100, "reason": ""})

        def _boom(*a, **k):
            raise OSError("no python")
        buf = io.StringIO()
        with mock.patch.object(hr.subprocess, "run", _boom):
            with contextlib.redirect_stdout(buf):
                ok = hr.ensure_precalc_ready(self.day)
        self.assertFalse(ok)
        self.assertIn("HOTRELOAD_PRECAL_ENSURE_FAIL reason=exec_OSError",
                      buf.getvalue())

        class R:
            returncode = 1
            stdout = ""
            stderr = ""
        buf2 = io.StringIO()
        with mock.patch.object(hr.subprocess, "run", lambda *a, **k: R()):
            with contextlib.redirect_stdout(buf2):
                ok2 = hr.ensure_precalc_ready(self.day)
        self.assertFalse(ok2)
        self.assertIn("HOTRELOAD_PRECAL_ENSURE_FAIL day=%s reason=day_or_empty"
                      % self.day, buf2.getvalue())

    def test_bake_shared_flag_respects_no_pregen_and_fanout_timeout(self):
        src = open(HOT_PATH, encoding="utf-8").read()
        start = src.index("if args.bake_shared:")
        end = src.index("if args.account_uid", start)
        body = src[start:end]
        self.assertIn("if not args.no_pregen:", body)
        self.assertIn("ensure_precalc_ready(_shared_day())", body)
        self.assertIn("return bake_shared()", body)
        self.assertLess(body.index("if not args.no_pregen:"),
                        body.index("return bake_shared()"))
        fan = open(FAN_PATH, encoding="utf-8").read()
        self.assertIn("bake_shared_once(timeout_sec=max(900, args.timeout))",
                      fan)
        self.assertIn("def bake_shared_once(timeout_sec=300):", fan)


class DailyBarsNeedTest(unittest.TestCase):
    def setUp(self):
        self.mod = _load(HOT_PATH, "hot_need_t")
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        root = self.tmp.name
        self.build = os.path.join(root, "build")
        os.makedirs(os.path.join(self.build, "qmt_gateway"))
        self.mod.BUILD_DIR = self.build
        self.mod.HOTRELOAD_DB = os.path.join(root, "research.db")
        self.mod.LIVE_DB = os.path.join(root, "live.db")
        self.mod.SHARED_DOC_PATH = os.path.join(root, "shared.json")
        self.current = {"argv": []}
        self.counter = os.path.join(root, "count")
        self.fake = os.path.join(root, "fake_export.py")
        fake_src = (
            "#!" + sys.executable + "\n"
            "import json, os, sys\n"
            "args = sys.argv[1:]\n"
            "out = args[args.index('--out') + 1]\n"
            "with open(os.environ['FAKE_ARGV'], 'w', encoding='utf-8') as fh:\n"
            "    json.dump(args, fh)\n"
            "with open(os.environ['FAKE_COUNT'], 'a', encoding='utf-8') as fh:\n"
            "    fh.write('x')\n"
            "rc = int(os.environ.get('FAKE_RC', '0'))\n"
            "if rc:\n"
            "    sys.exit(rc)\n"
            "body = os.environ.get('FAKE_BODY', '')\n"
            "if body == '__INVALID__':\n"
            "    with open(out, 'w', encoding='utf-8') as fh:\n"
            "        fh.write('{not json')\n"
            "else:\n"
            "    with open(out, 'w', encoding='utf-8') as fh:\n"
            "        fh.write(body)\n"
        )
        with open(self.fake, "w", encoding="utf-8") as fh:
            fh.write(fake_src)
        os.chmod(self.fake, os.stat(self.fake).st_mode | stat.S_IXUSR)
        self.argv_file = os.path.join(root, "argv.json")
        self.env_old = {}
        self._set_env({
            "EXPORT_DAILY_BARS_NEED_BIN": self.fake,
            "FAKE_ARGV": self.argv_file,
            "FAKE_COUNT": self.counter,
            "FAKE_BODY": json.dumps(self._doc()),
            "FAKE_RC": "0",
        })
        self.t0 = datetime.datetime(2026, 12, 28, 0, 30,
                                    tzinfo=datetime.timezone.utc)

    def _doc(self, day="20261222", **kw):
        doc = {
            "day": day, "basis": "front", "volume_unit": "share",
            "days": 80, "max_codes": 2000, "generated_at": self.t0.isoformat()
            if hasattr(self, "t0") else
            datetime.datetime(2026, 12, 28, 0, 30,
                              tzinfo=datetime.timezone.utc).isoformat(),
            "items": [{"code": "600000.SH", "missing_days": []}],
        }
        doc.update(kw)
        return doc

    def _set_env(self, mapping):
        for key, val in mapping.items():
            self.env_old.setdefault(key, os.environ.get(key))
            os.environ[key] = val
        self.addCleanup(self._restore_env)

    def _restore_env(self):
        for key, val in list(self.env_old.items()):
            if val is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = val
            self.env_old.pop(key, None)

    def test_cache_constant_and_success_argv(self):
        self.assertEqual(self.mod.DAILY_BARS_NEED_CACHE_SEC, 600.0)
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            doc = self.mod.bake_daily_bars_need(
                "20261222", codes=["600000.SH", "000001.SZ"], now=self.t0)
        self.assertEqual(doc["day"], "20261222")
        self.assertEqual(doc["items"][0]["code"], "600000.SH")
        argv = json.load(open(self.argv_file, encoding="utf-8"))
        self.assertEqual(argv[0], "--db")
        self.assertEqual(argv[1], self.mod.HOTRELOAD_DB)
        self.assertIn("--holdings-db", argv)
        self.assertIn(self.mod.LIVE_DB, argv)
        self.assertEqual(argv[argv.index("--day") + 1], "20261222")
        self.assertEqual(argv[argv.index("--pool") + 1], "shared")
        self.assertEqual(argv[argv.index("--shared") + 1],
                         self.mod.SHARED_DOC_PATH)
        self.assertEqual(argv[argv.index("--codes") + 1],
                         "600000.SH,000001.SZ")
        self.assertEqual(argv[argv.index("--out") + 1],
                         os.path.join(self.build, "daily_bars_need.json.tmp"))
        self.assertFalse(os.path.exists(
            os.path.join(self.build, "daily_bars_need.json.tmp")))
        cached = json.load(open(os.path.join(self.build,
                                             "daily_bars_need.json"),
                                encoding="utf-8"))
        self.assertEqual(cached["day"], "20261222")

    def test_cache_reuse_and_expiry(self):
        self.mod.bake_daily_bars_need("20261222", now=self.t0)
        self.assertEqual(len(open(self.counter).read()), 1)
        # Within 600s: cached, no re-exec even with a different env body.
        os.environ["FAKE_BODY"] = json.dumps(self._doc(day="20261222",
                                                       items=[]))
        doc2 = self.mod.bake_daily_bars_need(
            "20261222", now=self.t0 + datetime.timedelta(seconds=599))
        self.assertEqual(len(open(self.counter).read()), 1)
        self.assertEqual(len(doc2["items"]), 1)
        # At 601s: expired -> re-exec.
        doc3 = self.mod.bake_daily_bars_need(
            "20261222", now=self.t0 + datetime.timedelta(seconds=601))
        self.assertEqual(len(open(self.counter).read()), 2)
        self.assertEqual(doc3["items"], [])
        # Different day forces re-exec.
        os.environ["FAKE_BODY"] = json.dumps(self._doc(day="20261223"))
        doc4 = self.mod.bake_daily_bars_need("20261223", now=self.t0)
        self.assertEqual(len(open(self.counter).read()), 3)
        self.assertEqual(doc4["day"], "20261223")

    def test_failure_paths_return_empty_and_log_stale(self):
        # Binary missing.
        os.environ["EXPORT_DAILY_BARS_NEED_BIN"] = os.path.join(
            self.tmp.name, "nope")
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = self.mod.bake_daily_bars_need("20261222", now=self.t0)
        self.assertEqual(out, {})
        self.assertIn("HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE reason=binary_absent",
                      buf.getvalue())
        # Restore binary, rc != 0.
        os.environ["EXPORT_DAILY_BARS_NEED_BIN"] = self.fake
        os.environ["FAKE_RC"] = "7"
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = self.mod.bake_daily_bars_need("20261222", now=self.t0)
        self.assertEqual(out, {})
        self.assertIn("HOTRELOAD_SHARED_DAILY_BARS_NEED_STALE reason=rc_7",
                      buf.getvalue())
        os.environ["FAKE_RC"] = "0"
        # Invalid JSON.
        os.environ["FAKE_BODY"] = "__INVALID__"
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = self.mod.bake_daily_bars_need("20261222", now=self.t0)
        self.assertEqual(out, {})
        self.assertIn("reason=invalid_json", buf.getvalue())
        # Day mismatch.
        os.environ["FAKE_BODY"] = json.dumps(self._doc(day="20261221"))
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = self.mod.bake_daily_bars_need("20261222", now=self.t0)
        self.assertEqual(out, {})
        self.assertIn("reason=day_mismatch", buf.getvalue())
        # Items missing.
        doc = self._doc()
        doc.pop("items")
        os.environ["FAKE_BODY"] = json.dumps(doc)
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = self.mod.bake_daily_bars_need("20261222", now=self.t0)
        self.assertEqual(out, {})
        self.assertIn("reason=items_missing", buf.getvalue())
        # Basis mismatch.
        os.environ["FAKE_BODY"] = json.dumps(self._doc(basis="back"))
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = self.mod.bake_daily_bars_need("20261222", now=self.t0)
        self.assertEqual(out, {})
        self.assertIn("reason=basis_mismatch", buf.getvalue())
        # Volume unit mismatch.
        os.environ["FAKE_BODY"] = json.dumps(self._doc(volume_unit="lot"))
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = self.mod.bake_daily_bars_need("20261222", now=self.t0)
        self.assertEqual(out, {})
        self.assertIn("reason=basis_mismatch", buf.getvalue())
        # Exec error (non-executable existing file).
        noexec = os.path.join(self.tmp.name, "noexec.bin")
        open(noexec, "w").close()
        os.environ["EXPORT_DAILY_BARS_NEED_BIN"] = noexec
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = self.mod.bake_daily_bars_need("20261222", now=self.t0)
        self.assertEqual(out, {})
        self.assertIn("reason=exec_error", buf.getvalue())
        # Nothing cached on failure.
        self.assertFalse(os.path.exists(
            os.path.join(self.build, "daily_bars_need.json")))


class KeySplitAndDigestTest(unittest.TestCase):
    def setUp(self):
        self.mod = _load(HOT_PATH, "hot_keys_t")

    def test_runtime_and_shared_key_faces(self):
        hr = self.mod
        self.assertEqual(len(hr.ACCOUNT_RUNTIME_KEYS & hr.SHARED_RUNTIME_KEYS), 0)
        self.assertEqual(
            hr.ACCOUNT_RUNTIME_KEYS,
            hr.RUNTIME_PARAM_KEYS - hr.SHARED_RUNTIME_KEYS)
        self.assertIn("daily_bars_upload_enabled", hr.RUNTIME_PARAM_KEYS)
        self.assertNotIn("daily_bars_upload_enabled", hr.SHARED_RUNTIME_KEYS)
        self.assertIn("daily_bars_need", hr.SHARED_RUNTIME_KEYS)
        self.assertNotIn("daily_bars_need", hr.RUNTIME_PARAM_KEYS)
        self.assertIn("minute_bars_upload_enabled", hr.RUNTIME_PARAM_KEYS)
        self.assertNotIn("minute_bars_upload_enabled", hr.SHARED_RUNTIME_KEYS)
        self.assertIn("minute_bars_need", hr.SHARED_RUNTIME_KEYS)
        self.assertNotIn("minute_bars_need", hr.RUNTIME_PARAM_KEYS)
        self.assertIn("daily_bars_upload_enabled", hr.ACCOUNT_RUNTIME_KEYS)
        self.assertNotIn("daily_bars_need", hr.ACCOUNT_RUNTIME_KEYS)
        for key in ("daily_bars_box_slot", "daily_bars_box_count"):
            self.assertIn(key, hr.RUNTIME_PARAM_KEYS)
            self.assertIn(key, hr.ACCOUNT_RUNTIME_KEYS)
            self.assertNotIn(key, hr.SHARED_RUNTIME_KEYS)
        # Static surfaces must stay free of both runtime keys.
        knobs = open(os.path.join(REPO, "internal", "config",
                                  "carrier_knobs.go"), encoding="utf-8").read()
        self.assertNotIn("daily_bars_upload_enabled", knobs)
        self.assertNotIn("daily_bars_need", knobs)
        self.assertNotIn("daily_bars_box_slot", knobs)
        self.assertNotIn("daily_bars_box_count", knobs)
        params_path = os.path.join(REPO, "qmt_gateway",
                                   "local_executor_params.json")
        raw = open(params_path, encoding="utf-8").read()
        self.assertNotIn("daily_bars_upload_enabled", raw)
        self.assertNotIn("daily_bars_need", raw)
        self.assertNotIn("daily_bars_box_slot", raw)
        self.assertNotIn("daily_bars_box_count", raw)
        lexec = open(os.path.join(REPO, "qmt_gateway",
                                  "local_executor.py"), encoding="utf-8").read()
        self.assertNotIn("daily_bars_box_slot", lexec)
        self.assertNotIn("daily_bars_box_count", lexec)
        # bake_shared does not write the account-level upload switch.
        src = open(HOT_PATH, encoding="utf-8").read()
        start = src.index("def bake_shared(")
        end = src.index("\ndef ", start + 10)
        self.assertNotIn("daily_bars_upload_enabled", src[start:end])
        # admin+facai both enable daily upload; other accounts stay false.
        hr.DEFAULT_ACCOUNT_UID = "u_default"
        self.assertTrue(hr.daily_bars_upload_enabled_for_account("u_default"))
        self.assertTrue(hr.daily_bars_upload_enabled_for_account(
            "u_1788408282454044500"))
        self.assertFalse(hr.daily_bars_upload_enabled_for_account("u_other"))
        self.assertEqual(
            src.count('doc2["params"]["daily_bars_upload_enabled"] ='), 1)
        idx = src.index('doc2["params"]["daily_bars_upload_enabled"] =')
        self.assertIn("daily_bars_upload_enabled_for_account(ACCOUNT_UID)",
                      src[idx:idx + 220])
        self.assertEqual(
            src.count('doc2["params"]["daily_bars_box_slot"] ='), 1)
        self.assertEqual(
            src.count('doc2["params"]["daily_bars_box_count"] ='), 1)
        self.assertEqual(src.count('"daily_bars_box": [_daily_b_box_slot, _daily_b_box_count]'), 1)

    def test_daily_bars_need_slot_filter(self):
        hr = self.mod
        old_uid = hr.DEFAULT_ACCOUNT_UID
        old_env = os.environ.get("DAILY_BARS_UPLOAD_UIDS")
        try:
            hr.DEFAULT_ACCOUNT_UID = "u_admin"
            os.environ.pop("DAILY_BARS_UPLOAD_UIDS", None)
            uids = hr.daily_bars_upload_uids()
            self.assertEqual(uids, ("u_admin", "u_1788408282454044500"))
            s0, c0 = hr.daily_bars_box_slot("u_admin")
            s1, c1 = hr.daily_bars_box_slot("u_1788408282454044500")
            self.assertEqual((s0, c0), (0, 2))
            self.assertEqual((s1, c1), (1, 2))
            self.assertEqual(hr.daily_bars_box_slot("u_other"), (-1, 0))
            items = [{"code": "c%d" % i, "days": ["20261225"]}
                     for i in range(6)]
            a = [items[i]["code"] for i in range(len(items))
                 if i % c0 == s0]
            b = [items[i]["code"] for i in range(len(items))
                 if i % c1 == s1]
            self.assertEqual(a, ["c0", "c2", "c4"])
            self.assertEqual(b, ["c1", "c3", "c5"])
            self.assertEqual(sorted(a + b), sorted(it["code"] for it in items))
            self.assertFalse(set(a) & set(b))
            # Missing/empty need is safe.
            self.assertEqual([items[i]["code"] for i in range(0)
                              if i % c0 == s0], [])
            os.environ["DAILY_BARS_UPLOAD_UIDS"] = "u_admin,u_x"
            self.assertEqual(hr.daily_bars_upload_uids(), ("u_admin", "u_x"))
            self.assertTrue(hr.daily_bars_upload_enabled_for_account("u_x"))
            self.assertFalse(hr.daily_bars_upload_enabled_for_account(
                "u_1788408282454044500"))
            self.assertEqual(hr.daily_bars_box_slot("u_x"), (1, 2))
        finally:
            hr.DEFAULT_ACCOUNT_UID = old_uid
            if old_env is None:
                os.environ.pop("DAILY_BARS_UPLOAD_UIDS", None)
            else:
                os.environ["DAILY_BARS_UPLOAD_UIDS"] = old_env

    def test_pregen_and_hotreload_threshold_same_source(self):
        hr = self.mod
        pre = _load(PRE_PATH, "pregen_threshold_t")
        self.assertEqual(hr.PREGEN_SHARED_MIN_COVERAGE, 50)
        self.assertEqual(pre.PREGEN_SHARED_MIN_COVERAGE,
                         hr.PREGEN_SHARED_MIN_COVERAGE)
        src = open(PRE_PATH, encoding="utf-8").read()
        self.assertNotIn("50 * max(1, len(symbols))", src)
        self.assertIn("low_box_daily_coverage", src)
        self.assertIn("PREGEN_SHARED_MIN_COVERAGE", src)
        self.assertEqual(pre.coverage_gate_reason(1, 1456, 50),
                         "low_box_daily_coverage")
        self.assertEqual(pre.coverage_gate_reason(0, 1456, 50),
                         "no_box_daily")

    def test_shared_runtime_digest_daily_branch(self):
        hr = self.mod
        base = {
            "day": "20261222", "basis": "front", "volume_unit": "share",
            "days": 80, "max_codes": 2000,
            "generated_at": "2026-12-28T00:30:00+00:00",
            "items": [{"code": "600000.SH", "missing_days": ["20261218"]}],
        }
        moved = dict(base, generated_at="2026-12-28T01:30:00+00:00",
                     baked_at="2026-12-28T02:00:00+08:00")
        self.assertEqual(hr.shared_runtime_digest("daily_bars_need", base),
                         hr.shared_runtime_digest("daily_bars_need", moved))
        self.assertNotEqual(
            hr.shared_runtime_digest("daily_bars_need", base),
            hr.shared_runtime_digest(
                "daily_bars_need",
                dict(base, items=[{"code": "000001.SZ",
                                   "missing_days": []}])))
        self.assertNotEqual(
            hr.shared_runtime_digest("daily_bars_need", base),
            hr.shared_runtime_digest("daily_bars_need",
                                     dict(base, basis="back")))
        self.assertNotEqual(
            hr.shared_runtime_digest("daily_bars_need", base),
            hr.shared_runtime_digest("daily_bars_need",
                                     dict(base, volume_unit="lot")))
        self.assertNotEqual(
            hr.shared_runtime_digest("daily_bars_need", base),
            hr.shared_runtime_digest("daily_bars_need", dict(base, days=20)))
        self.assertNotEqual(
            hr.shared_runtime_digest("daily_bars_need", base),
            hr.shared_runtime_digest("daily_bars_need",
                                     dict(base, max_codes=100)))
        self.assertNotEqual(
            hr.shared_runtime_digest("daily_bars_need", base),
            hr.shared_runtime_digest("daily_bars_need",
                                     dict(base, day="20261223")))
        src = open(HOT_PATH, encoding="utf-8").read()
        self.assertIn('"daily_bars_need": shared_runtime_digest(', src)
        self.assertIn('"daily_bars_need",\n                              shared_params.get("daily_bars_need")',
                      src)


class FixedTzDateTest(unittest.TestCase):
    def setUp(self):
        self.hr = _load(HOT_PATH, "hot_tz_t")
        self.fan = _load(FAN_PATH, "fan_tz_t")
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = self.tmp.name

    def test_shared_day_helpers_fixed_utc8(self):
        hr = self.hr
        self.assertEqual(hr._shared_day(), _bj_today())
        self.assertEqual(hr._shared_day_dash(), _bj_today_dash())
        now = hr._bj_now()
        self.assertEqual(now.utcoffset(), datetime.timedelta(hours=8))
        self.assertNotEqual(str(now.tzinfo), "local")
        # Naive datetime is treated as UTC then converted to +08:00.
        conv = hr._as_beijing(datetime.datetime(2026, 12, 27, 20, 0, 0))
        self.assertEqual(conv.strftime("%Y%m%d"), "20261228")
        self.assertEqual(conv.strftime("%H:%M:%S"), "04:00:00")
        self.assertEqual(conv.utcoffset(), datetime.timedelta(hours=8))
        aware = datetime.datetime(2026, 12, 27, 20, 0, 0,
                                  tzinfo=datetime.timezone.utc)
        self.assertEqual(hr._as_beijing(aware), conv)

    def test_merge_side_policy_uses_beijing_day(self):
        hr = self.hr
        now = hr._bj_now()
        day = hr._shared_day()
        out = hr.merge_side_policy({}, {"day": day, "mode": "bull",
                                        "level": 3, "allow_new": True,
                                        "allow_add": True,
                                        "target_multiplier": 1.0,
                                        "left_weight": 1.0,
                                        "right_weight": 1.0}, {}, now)
        self.assertEqual(out["day"], day)
        self.assertTrue(out["allow_new"])
        stale = hr.merge_side_policy({}, {"day": "20000101"}, {}, now)
        self.assertEqual(stale["day"], day)
        self.assertEqual(stale["reason"], "side_policy_state_missing")

    def test_bake_tp_plan_day_key_and_baked_at_beijing(self):
        hr = self.hr
        hr.DATA_DIR = self.root
        hr.ACCOUNT_UID = "u_tz_test"
        hr.BUILD_DIR = os.path.join(self.root, "build")
        os.makedirs(os.path.join(hr.BUILD_DIR, "qmt_gateway"))
        live = os.path.join(self.root, "live.db")
        research = os.path.join(self.root, "research.db")
        hr.LIVE_DB = live
        hr.HOTRELOAD_DB = research
        conn = sqlite3.connect(live)
        conn.execute("CREATE TABLE fills (id INTEGER PRIMARY KEY, user_id TEXT,"
                     " code TEXT, side TEXT, qty REAL, traded_at TEXT,"
                     " signal_id TEXT, price REAL, fee REAL)")
        conn.execute("CREATE TABLE real_positions (user_id TEXT, ts_code TEXT,"
                     " qty REAL, highest_price REAL)")
        conn.execute("CREATE TABLE position_flags (user_id TEXT, ts_code TEXT,"
                     " hold_only INTEGER, defensive INTEGER, priority INTEGER)")
        conn.execute("INSERT INTO fills (user_id, code, side, qty, traded_at,"
                     " signal_id, price, fee) VALUES (?,?,?,?,?,?,?,?)",
                     ("u_tz_test", "600000", "买入", 100,
                      "2026-12-20 09:35:00", "buy:600000:dragon:20261220",
                      10.0, 5.0))
        conn.execute("INSERT INTO real_positions VALUES (?,?,?,?)",
                     ("u_tz_test", "600000.SH", 100, 11.0))
        conn.commit()
        conn.close()
        rconn = sqlite3.connect(research)
        rconn.execute("CREATE TABLE daily (ts_code TEXT, trade_date TEXT,"
                      " high REAL, close REAL)")
        rconn.execute("CREATE TABLE stocks (ts_code TEXT, name TEXT)")
        rconn.execute("INSERT INTO daily VALUES (?,?,?,?)",
                      ("600000.SH", "20261225", 12.0, 11.5))
        rconn.execute("INSERT INTO stocks VALUES (?,?)",
                      ("600000.SH", "浦发银行"))
        rconn.commit()
        rconn.close()
        hr.box_key_allocated = lambda uid, data_dir=None: True
        hr._load_sector_map = lambda: {}
        hr._load_sector_src_map = lambda: {}
        hr.load_precalc = lambda: ({}, {})
        hr._load_pool_config = lambda: ([], [])
        hr._load_seesaw_prev = lambda: None
        hr._save_seesaw_prev = lambda state: None
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            plan = hr.bake_tp_plan(qc={"qmt": {"enabled": True}},
                                   sector_trend={})
        self.assertEqual(list(plan.keys()), [hr._shared_day()])
        self.assertEqual(list(plan.keys()), [_bj_today()])
        row = plan[hr._shared_day()]["600000"]
        self.assertEqual(row["open_date"], "2026-12-20")
        self.assertEqual(row["strategy"], "dragon")
        self.assertAlmostEqual(row["prev_close"], 11.5)
        self.assertAlmostEqual(row["cost"], 10.05)
        self.assertTrue(row["trend"]["baked_at"].endswith("+08:00"))

    def test_fanout_opslog_fixed_utc8(self):
        fan = self.fan
        fan.DATA_DIR = self.root
        fan._opslog("TZTEST", "hello")
        day = _bj_today()
        path = os.path.join(self.root, "opslog", "opslog-%s.log" % day)
        self.assertTrue(os.path.exists(path), os.listdir(
            os.path.join(self.root, "opslog")))
        line = open(path, encoding="utf-8").read()
        self.assertIn(" [TZTEST] hello", line)
        self.assertTrue(line.startswith(_bj_today_dash()),
                        (line, _bj_today_dash()))
        src = open(FAN_PATH, encoding="utf-8").read()
        self.assertIn("datetime.timedelta(hours=8)", src)


if __name__ == "__main__":
    unittest.main()
