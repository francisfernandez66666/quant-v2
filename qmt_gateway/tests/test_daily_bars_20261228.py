# test_daily_bars_20261228.py -- §DAILY-BARS-BOX box-side QMT daily pump.
#
# Pure ASCII (lives next to sandbox artifact tests). Covers:
#   1) day8/day conversions use fixed UTC+8 (host TZ independent);
#   2) _daily_bars_fetch explicit front adjustment on both signatures,
#      no_date_column / qmt_error failure modes;
#   3) _daily_bars_rows_from_payload list and column shapes, filtering,
#      malformed rows dropped, volume x shares_per_lot;
#   4) _daily_bars_pack format, 16-row chunking, seq/total, ASCII;
#   5) _daily_bars_pump gate is True, need validation, day rollover, future
#      skip, budget/max-items defaults, dedup, failure lines, exception
#      swallow and run_round ordering; sandbox negative locks.
import copy
import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime
from unittest import mock

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
GW_DIR = os.path.join(REPO, "qmt_gateway")
BUILDER = os.path.join(REPO, "scripts", "build_local_executor.py")
sys.path.insert(0, GW_DIR)

import report_uplink as up


def _build(out_dir):
    proc = subprocess.run(
        [sys.executable, BUILDER, "--target", "sandbox", "--out-dir", out_dir],
        capture_output=True, text=True, cwd=REPO)
    path = ""
    for token in proc.stdout.replace("\n", " ").split():
        if token.startswith("artifact="):
            path = token.split("=", 1)[1]
    return proc.returncode, proc.stdout + proc.stderr, path


def _load(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class _Ctx(object):
    def __init__(self, payload=None, raise_on_get=False, detail=None):
        self.payload = payload
        self.raise_on_get = raise_on_get
        self.detail = detail
        self.calls = []

    def get_market_data_ex(self, *args, **kwargs):
        self.calls.append((args, kwargs))
        if self.raise_on_get:
            raise RuntimeError("boom")
        if callable(self.payload):
            return self.payload(args, kwargs)
        return self.payload

    def get_instrument_detail(self, code):
        if self.detail is None:
            return None
        return dict(self.detail)


def _day_rows(days=("20261224", "20261225"), base=10.0):
    rows = []
    for idx, day in enumerate(days):
        p = base + idx
        rows.append({
            "time": day, "open": p, "high": p + 0.5, "low": p - 0.5,
            "close": p + 0.2, "volume": 100, "amount": 100000.0,
        })
    return rows


def _payload_of(rows, code="000521.SZ"):
    entry = {
        "time": [r["time"] for r in rows],
        "open": [r["open"] for r in rows],
        "high": [r["high"] for r in rows],
        "low": [r["low"] for r in rows],
        "close": [r["close"] for r in rows],
        "volume": [r["volume"] for r in rows],
        "amount": [r["amount"] for r in rows],
    }
    return {code: entry}


class DailyBarsPureTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_daily_bars_pure")

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def test_valid_day8_and_ymd_conversion(self):
        mod = self.mod
        self.assertTrue(mod._daily_bars_valid_day8("20261228"))
        self.assertTrue(mod._daily_bars_valid_day8("20240229"))
        for bad in ("", "20260229", "20261301", "20260010", "19900101x",
                    "19890101", "21010101", "2026122"):
            self.assertFalse(mod._daily_bars_valid_day8(bad), bad)
        self.assertEqual(mod._daily_bars_ymd_from_days(0), "19700101")
        # 20261228 minus 1970-01-01 = 20815 days (fixed calendar arithmetic).
        self.assertEqual(mod._daily_bars_ymd_from_days(20815), "20261228")
        self.assertEqual(mod._daily_bars_ymd_from_days(19723), "20240101")

    def test_day8_shapes_and_fixed_utc8(self):
        mod = self.mod
        self.assertEqual(mod._daily_bars_day8(20261225), "20261225")
        self.assertEqual(mod._daily_bars_day8("20261225"), "20261225")
        self.assertEqual(mod._daily_bars_day8("2026-12-25"), "20261225")
        self.assertEqual(mod._daily_bars_day8("2026/12/25 00:00:00"), "20261225")
        self.assertEqual(mod._daily_bars_day8(1797900000), "20261222")
        self.assertEqual(mod._daily_bars_day8(1797900000000), "20261222")
        self.assertEqual(mod._daily_bars_day8("1797900000"), "20261222")
        # UTC midnight crossing must use UTC+8, never host local timezone.
        self.assertEqual(mod._daily_bars_day8(1798389000), "20261228")
        self.assertEqual(mod._daily_bars_day8(1798387199), "20261227")
        for bad in (None, True, False, "", "abc", 0, -1, float("nan"),
                    float("inf"), 20260229):
            self.assertEqual(mod._daily_bars_day8(bad), "", repr(bad))

    def test_fetch_explicit_front_both_signatures(self):
        mod = self.mod
        payload = _payload_of(_day_rows())
        ctx = _Ctx(payload)
        got, why = mod._daily_bars_fetch(ctx, "000521", "20261220", "20261225")
        self.assertEqual(why, "")
        self.assertEqual(got, payload)
        self.assertEqual(len(ctx.calls), 1)
        args, kwargs = ctx.calls[0]
        self.assertEqual(args[2], "1d")
        self.assertEqual(args[6], "front")
        self.assertEqual(args[1], ["000521.SZ"])
        self.assertIn("time", args[0])

        # First call raises -> keyword shape with dividend_type=front.
        class Ctx2(object):
            def __init__(self):
                self.calls = []

            def get_market_data_ex(self, *args, **kwargs):
                self.calls.append((args, kwargs))
                if not kwargs:
                    raise TypeError("positional unsupported")
                return payload

        ctx2 = Ctx2()
        got2, why2 = mod._daily_bars_fetch(ctx2, "000521", "20261220", "20261225")
        self.assertEqual(why2, "")
        self.assertEqual(got2, payload)
        self.assertEqual(len(ctx2.calls), 2)
        self.assertEqual(ctx2.calls[1][1].get("dividend_type"), "front")

    # 锁定缺日期列与坏载荷分支：返回可诊断原因且不发出任何日线事件。
    def test_fetch_missing_date_column_and_errors(self):
        mod = self.mod
        logs = []
        orig_log = mod._log
        mod._log = lambda text: logs.append(str(text))
        try:
            mod._STATE["warned"] = {}
            no_time = {"000521.SZ": {
                "open": [10.0], "high": [10.5], "low": [9.5],
                "close": [10.2], "volume": [100], "amount": [1000.0]}}
            got, why = mod._daily_bars_fetch(
                _Ctx(no_time), "000521.SZ", "20261220", "20261225")
            self.assertEqual(got, [])
            self.assertEqual(why, "no_date_column")
            self.assertTrue(any("DAILY_BARS_FAIL no_date_column" in x for x in logs))
            # second call warns once only
            logs[:] = []
            got2, why2 = mod._daily_bars_fetch(
                _Ctx(no_time), "000521.SZ", "20261220", "20261225")
            self.assertEqual(why2, "no_date_column")
            self.assertEqual([x for x in logs if "no_date_column" in x], [])
            # non-callable / raising getter -> qmt_error
            class NoGetter(object):
                pass
            self.assertEqual(mod._daily_bars_fetch(NoGetter(), "000521.SZ",
                                                   "20261220", "20261225"),
                             ([], "qmt_error"))
            self.assertEqual(mod._daily_bars_fetch(
                _Ctx(raise_on_get=True), "000521.SZ", "20261220", "20261225"),
                ([], "qmt_error"))
        finally:
            mod._log = orig_log

    def test_rows_list_and_column_shapes(self):
        mod = self.mod
        rows = _day_rows()
        out = mod._daily_bars_rows_from_payload(
            rows, "000521.SZ", ["20261224"], shares_per_lot=100)
        self.assertEqual(len(out), 1)
        row = out[0]
        self.assertEqual(row["day"], "20261224")
        self.assertAlmostEqual(row["open"], 10.0)
        self.assertAlmostEqual(row["high"], 10.5)
        self.assertAlmostEqual(row["low"], 9.5)
        self.assertAlmostEqual(row["close"], 10.2)
        self.assertAlmostEqual(row["volume"], 10000.0)
        self.assertAlmostEqual(row["amount"], 100000.0)

        out_cols = mod._daily_bars_rows_from_payload(
            _payload_of(rows), "000521.SZ", ["20261224", "20261225"])
        self.assertEqual([r["day"] for r in out_cols], ["20261224", "20261225"])
        self.assertAlmostEqual(out_cols[1]["volume"], 10000.0)

        class Entry(object):
            pass
        entry = Entry()
        entry.time = [row["time"] for row in rows]
        for key in ("open", "high", "low", "close", "volume", "amount"):
            setattr(entry, key, [row[key] for row in rows])
        out_attr = mod._daily_bars_rows_from_payload(
            {"000521.SZ": entry}, "000521.SZ", None, shares_per_lot=10)
        self.assertEqual(len(out_attr), 2)
        self.assertAlmostEqual(out_attr[0]["volume"], 1000.0)

        # Empty need set -> [] (no days requested).
        self.assertEqual(mod._daily_bars_rows_from_payload(rows, "000521.SZ", []), [])

    # 锁定非法数值/区间倒挂/负量/重复行逐条丢弃，合法行保留且不改 volume 单位。
    def test_rows_drop_malformed_nonfinite_range_negative(self):
        mod = self.mod
        good = _day_rows(("20261224",))
        bad = [
            {"time": "20261225", "open": -1, "high": 10.5, "low": 9.5,
             "close": 10.2, "volume": 100, "amount": 1000.0},
            {"time": "bad", "open": 10, "high": 10.5, "low": 9.5,
             "close": 10.2, "volume": 100, "amount": 1000.0},
            {"time": "20261226", "open": 0, "high": 10.5, "low": 9.5,
             "close": 10.2, "volume": 100, "amount": 1000.0},
            {"time": "20261226", "open": 10, "high": 10.5, "low": 9.5,
             "close": float("nan"), "volume": 100, "amount": 1000.0},
            {"time": "20261226", "open": 10, "high": 10.05, "low": 9.5,
             "close": 10.5, "volume": 100, "amount": 1000.0},
            {"time": "20261226", "open": 10, "high": 10.5, "low": 9.5,
             "close": 10.2, "volume": -1, "amount": 1000.0},
            {"time": "20261226", "open": 10, "high": 10.5, "low": 9.5,
             "close": 10.2, "volume": 100, "amount": -1},
        ]
        out = mod._daily_bars_rows_from_payload(
            good + bad, "000521.SZ", None)
        self.assertEqual(len(out), 1)
        self.assertEqual(out[0]["day"], "20261224")
        # Invalid shares_per_lot falls back to 100.
        out2 = mod._daily_bars_rows_from_payload(
            good, "000521.SZ", None, shares_per_lot=0)
        self.assertAlmostEqual(out2[0]["volume"], 10000.0)
        out3 = mod._daily_bars_rows_from_payload(
            good, "000521.SZ", None, shares_per_lot="x")
        self.assertAlmostEqual(out3[0]["volume"], 10000.0)

    # §BOX-DAILY-K 2026-12-29：客户端日线载荷的列是"类数组"对象（pandas
    # Series / numpy 数组），旧读法只认 list/tuple ⇒ 每行都被判成坏行 ⇒
    # 盒端 118/118 次 DAILY_BARS_FAIL why=empty、box_daily_bars 全空。
    # 这里锁三条：类数组列可读、索引形态（DataFrame）日期可读、缺日期仍然拒收。
    def test_rows_accept_array_like_columns_and_index_shape(self):
        mod = self.mod

        class _Arr(object):
            """Stand-in for pandas Series / numpy array (iterable, not a list)."""

            def __init__(self, values):
                self._values = list(values)

            def __iter__(self):
                return iter(self._values)

            def __len__(self):
                return len(self._values)

        class _Entry(object):
            pass

        rows = _day_rows()
        entry = _Entry()
        entry.time = _Arr([r["time"] for r in rows])
        for key in ("open", "high", "low", "close", "volume", "amount"):
            setattr(entry, key, _Arr([r[key] for r in rows]))
        out = mod._daily_bars_rows_from_payload(
            {"000521.SZ": entry}, "000521.SZ", ["20261224", "20261225"])
        self.assertEqual([r["day"] for r in out], ["20261224", "20261225"])
        self.assertAlmostEqual(out[0]["close"], 10.2)
        self.assertAlmostEqual(out[0]["volume"], 10000.0)
        self.assertTrue(mod._daily_bars_has_time_column(
            {"000521.SZ": entry}, "000521.SZ"))

        # DataFrame 形态：日期在 index 里，没有 time 列。
        class _Frame(object):
            pass

        frame = _Frame()
        frame.index = _Arr([r["time"] for r in rows])
        for key in ("open", "high", "low", "close", "volume", "amount"):
            setattr(frame, key, _Arr([r[key] for r in rows]))
        out_idx = mod._daily_bars_rows_from_payload(
            {"000521.SZ": frame}, "000521.SZ", ["20261225"])
        self.assertEqual([r["day"] for r in out_idx], ["20261225"])
        self.assertTrue(mod._daily_bars_has_time_column(
            {"000521.SZ": frame}, "000521.SZ"))

        # 没有日期（既无 time 列也无 index）仍然 fail-closed。
        class _NoDate(object):
            pass

        nodate = _NoDate()
        for key in ("open", "high", "low", "close", "volume", "amount"):
            setattr(nodate, key, _Arr([r[key] for r in rows]))
        self.assertFalse(mod._daily_bars_has_time_column(
            {"000521.SZ": nodate}, "000521.SZ"))
        self.assertEqual(mod._daily_bars_rows_from_payload(
            {"000521.SZ": nodate}, "000521.SZ", None), [])

    # 锁定 DAILY_BARS v=1 打包格式、分块上限与纯 ASCII 约束，并验证往返解析一致。
    def test_pack_format_chunking_ascii_and_roundtrip(self):
        mod = self.mod
        rows = []
        for i in range(17):
            day_n = 20261101 + i
            rows.append({"day": str(day_n), "open": 10.0, "high": 10.5,
                         "low": 9.5, "close": 10.25, "volume": 1000.0,
                         "amount": 10250.0})
        rows.reverse()
        lines = mod._daily_bars_pack("000521.SZ", "20261228", 1, rows)
        self.assertEqual(len(lines), 2)
        self.assertTrue(lines[0].startswith(
            "DAILY_BARS v=1 src=qmt code=000521.SZ basis=front vol_unit=share "
            "batch=20261228-1 seq=1/2 data="))
        self.assertTrue(lines[1].startswith(
            "DAILY_BARS v=1 src=qmt code=000521.SZ basis=front vol_unit=share "
            "batch=20261228-1 seq=2/2 data="))
        for line in lines:
            line.encode("ascii")
        parsed1 = up._parse_daily_bars_line(lines[0])
        parsed2 = up._parse_daily_bars_line(lines[1])
        self.assertEqual(len(parsed1["rows"]), 16)
        self.assertEqual(len(parsed2["rows"]), 1)
        self.assertEqual(parsed1["rows"][0]["day"], "20261101")
        self.assertEqual(parsed2["rows"][0]["day"], "20261117")
        self.assertAlmostEqual(parsed1["rows"][0]["close"], 10.25)
        # Batch token with dash is preserved; empty rows -> [].
        lines2 = mod._daily_bars_pack(
            "000521.SZ", "20261228", "20261228-3", rows[:1])
        self.assertIn("batch=20261228-3", lines2[0])
        self.assertEqual(mod._daily_bars_pack("000521.SZ", "20261228", 1, []), [])


class DailyBarsPumpTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_daily_bars_pump")
        cls.base_params = copy.deepcopy(cls.mod.PARAMS)
        cls.base_state = copy.deepcopy(cls.mod._STATE)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        mod = self.mod
        mod.PARAMS.clear()
        mod.PARAMS.update(copy.deepcopy(self.base_params))
        mod._STATE.clear()
        mod._STATE.update(copy.deepcopy(self.base_state))
        self.logs = []
        self._orig_log = mod._log
        self._orig_now = mod._now_ts
        self._orig_warn = mod._warn_once
        mod._log = lambda text: self.logs.append(str(text))
        self.now = [1798423200.0]
        mod._now_ts = lambda: self.now[0]

    def tearDown(self):
        mod = self.mod
        mod._log = self._orig_log
        mod._now_ts = self._orig_now
        mod._warn_once = self._orig_warn

    def _enable(self, items):
        mod = self.mod
        mod.PARAMS["daily_bars_upload_enabled"] = True
        mod.PARAMS["daily_bars_need"] = {
            "day": "20261228", "basis": "front", "volume_unit": "share",
            "items": items}

    # 锁定开关必须显式 True 且 need 口径为 front/share 才允许拉取，否则 fail-closed。
    def test_gate_requires_true_and_valid_need(self):
        mod = self.mod
        moment = datetime(2026, 12, 28, 10, 0)
        ctx = _Ctx(_payload_of(_day_rows()))
        for val in (None, False, 1, "true"):
            if val is None:
                mod.PARAMS.pop("daily_bars_upload_enabled", None)
            else:
                mod.PARAMS["daily_bars_upload_enabled"] = val
            mod.PARAMS["daily_bars_need"] = {
                "basis": "front", "volume_unit": "share",
                "items": [{"code": "000521.SZ", "days": ["20261225"]}]}
            self.assertEqual(mod._daily_bars_pump(ctx, moment), 0)
            self.assertEqual(ctx.calls, [])
            self.assertEqual(self.logs, [])
            self.assertNotIn("daily_bars_box", mod._STATE)
        mod.PARAMS["daily_bars_upload_enabled"] = True
        for need in (None, {"basis": "none", "volume_unit": "share",
                            "items": [{"code": "000521.SZ", "days": ["20261225"]}]},
                     {"basis": "front", "volume_unit": "lot",
                      "items": [{"code": "000521.SZ", "days": ["20261225"]}]},
                     {"basis": "front", "volume_unit": "share", "items": []},
                     {"basis": "front", "volume_unit": "share"}):
            mod.PARAMS["daily_bars_need"] = need
            self.assertEqual(mod._daily_bars_pump(ctx, moment), 0)
            self.assertEqual(ctx.calls, [])

    def test_emits_only_needed_days_and_skips_future(self):
        mod = self.mod
        moment = datetime(2026, 12, 28, 10, 0)
        # 20261229 is beyond moment day -> skipped, never fetched.
        # 未来交易日跳过不拉取，只向 QMT 请求 need 中已到日的窗口。
        self._enable([{"code": "000521.SZ",
                       "days": ["20261229", "20261225", "20261224"]}])
        ctx = _Ctx(_payload_of(_day_rows(("20261224", "20261225", "20261226"))))
        self.assertEqual(mod._daily_bars_pump(ctx, moment), 1)
        self.assertEqual(len(ctx.calls), 1)
        lines = [l for l in self.logs if l.startswith("DAILY_BARS ")]
        self.assertEqual(len(lines), 1)
        doc = up._parse_daily_bars_line(lines[0])
        self.assertEqual(doc["code"], "000521.SZ")
        self.assertEqual(doc["batch"], "20261228-1")
        self.assertEqual([r["day"] for r in doc["rows"]],
                         ["20261224", "20261225"])
        self.assertAlmostEqual(doc["rows"][0]["volume"], 10000.0)
        pump_lines = [l for l in self.logs if l.startswith("DAILY_BARS_PUMP ")]
        self.assertEqual(len(pump_lines), 1)
        self.assertIn("day=20261228 attempted=1 ok=1 fail=0 need=1",
                      pump_lines[0])
        last = mod._STATE["daily_bars_pump_last"]
        self.assertEqual(last["day"], "20261228")
        self.assertEqual(last["attempted"], 1)
        self.assertEqual(last["ok"], 1)
        self.assertEqual(last["fail"], 0)
        self.assertEqual(last["need"], 1)
        # Same process day: emitted dedup -> no second fetch or lines.
        self.now[0] += 5
        self.logs[:] = []
        self.assertEqual(mod._daily_bars_pump(ctx, moment), 0)
        self.assertEqual(len(ctx.calls), 1)
        self.assertEqual([l for l in self.logs if l.startswith("DAILY_BARS ")], [])

    def test_future_only_item_not_fetched(self):
        mod = self.mod
        moment = datetime(2026, 12, 28, 10, 0)
        self._enable([{"code": "000521.SZ", "days": ["20261229"]}])
        ctx = _Ctx(_payload_of(_day_rows()))
        self.assertEqual(mod._daily_bars_pump(ctx, moment), 0)
        self.assertEqual(ctx.calls, [])
        self.assertTrue(any(l.startswith("DAILY_BARS_PUMP ") for l in self.logs))

    def test_day_rollover_resets_process_state(self):
        mod = self.mod
        day1 = datetime(2026, 12, 28, 10, 0)
        self._enable([{"code": "000521.SZ", "days": ["20261228"]}])
        ctx = _Ctx(_payload_of(_day_rows(("20261228",))))
        self.assertEqual(mod._daily_bars_pump(ctx, day1), 1)
        self.assertEqual(mod._STATE["daily_bars_box"]["day"], "20261228")
        day2 = datetime(2026, 12, 29, 10, 0)
        self.now[0] += 86400
        self.logs[:] = []
        self.assertEqual(mod._daily_bars_pump(ctx, day2), 1)
        self.assertEqual(mod._STATE["daily_bars_box"]["day"], "20261229")
        self.assertEqual(len(ctx.calls), 2)
        self.assertEqual(len([l for l in self.logs if l.startswith("DAILY_BARS ")]), 1)

    def test_default_budget_and_max_items(self):
        mod = self.mod
        moment = datetime(2026, 12, 28, 10, 0)
        items = [{"code": "%06d.SZ" % (i + 1), "days": ["20261225"]}
                 for i in range(3)]
        self._enable(items)

        def payload(args, kwargs):
            code = args[1][0]
            return {code: _payload_of(_day_rows(("20261225",)))[
                "000521.SZ"]}

        # 2026-12-29: baked PARAMS now carries the throughput knobs (20 / 8s);
        # pop them to exercise the code-level fallback when keys are absent.
        saved = {}
        for key in ("daily_bars_pump_budget_sec", "daily_bars_pump_max_items"):
            if key in mod.PARAMS:
                saved[key] = mod.PARAMS.pop(key)
        try:
            ctx = _Ctx(payload)
            # No pump knobs in PARAMS -> defaults are 2.0s budget and 2 items.
            self.assertEqual(mod._daily_bars_pump(ctx, moment), 2)
            self.assertEqual(len(ctx.calls), 2)
            # Next round rotates to the remaining item.
            self.assertEqual(mod._daily_bars_pump(ctx, moment), 1)
            self.assertEqual(len(ctx.calls), 3)
            codes = sorted(json.loads(json.dumps(up._parse_daily_bars_line(l)["code"]))
                           for l in self.logs if l.startswith("DAILY_BARS "))
            self.assertEqual(codes, ["000001.SZ", "000002.SZ", "000003.SZ"])
            # Budget exhausted before first fetch with default 2.0s.
            mod._STATE.pop("daily_bars_box", None)
            mod.PARAMS["daily_bars_need"] = {
                "basis": "front", "volume_unit": "share",
                "items": [{"code": "000521.SZ", "days": ["20261225"]}]}
            calls = {"n": 0}

            def now():
                calls["n"] += 1
                return 0.0 if calls["n"] == 1 else 2.1

            mod._now_ts = now
            ctx2 = _Ctx(_payload_of(_day_rows(("20261225",))))
            self.assertEqual(mod._daily_bars_pump(ctx2, moment), 0)
            self.assertEqual(ctx2.calls, [])
        finally:
            mod.PARAMS.update(saved)

    def test_baked_knobs_drive_pump(self):
        """2026-12-29: baked 20 items / 8s must drive a full single round."""
        # 烘入吞吐旋钮进 PARAMS 后，单轮应处理满 20 只（预算 8 秒不提前截断）
        mod = self.mod
        moment = datetime(2026, 12, 28, 10, 0)
        items = [{"code": "%06d.SZ" % (i + 1), "days": ["20261225"]}
                 for i in range(25)]
        self._enable(items)
        saved = (mod.PARAMS.get("daily_bars_pump_budget_sec"),
                 mod.PARAMS.get("daily_bars_pump_max_items"))
        mod.PARAMS["daily_bars_pump_budget_sec"] = 8.0
        mod.PARAMS["daily_bars_pump_max_items"] = 20
        try:
            def payload(args, kwargs):
                code = args[1][0]
                return {code: _payload_of(_day_rows(("20261225",)))[
                    "000521.SZ"]}
            ctx = _Ctx(payload)
            self.assertEqual(mod._daily_bars_pump(ctx, moment), 20)
            self.assertEqual(len(ctx.calls), 20)
        finally:
            for key, val in (("daily_bars_pump_budget_sec", saved[0]),
                             ("daily_bars_pump_max_items", saved[1])):
                if val is None:
                    mod.PARAMS.pop(key, None)
                else:
                    mod.PARAMS[key] = val

    def test_daily_bars_slot_sharding_filters_items(self):
        mod = self.mod
        moment = datetime(2026, 12, 28, 10, 0)
        items = [{"code": "%06d.SZ" % (i + 1), "days": ["20261225"]}
                 for i in range(6)]

        def payload(args, kwargs):
            code = args[1][0]
            return _payload_of(_day_rows(("20261225",)), code=code)

        # 按指定分片位与上限执行一轮泵，返回 (done, 发射码, PUMP 行, 客户端调用数)。
        def run_slot(slot, count, max_items=20, reset=True):
            mod.PARAMS.pop("daily_bars_box_slot", None)
            mod.PARAMS.pop("daily_bars_box_count", None)
            if reset:
                mod._STATE.pop("daily_bars_box", None)
                self.logs[:] = []
                self._enable(copy.deepcopy(items))
            mod.PARAMS["daily_bars_pump_budget_sec"] = 8.0
            mod.PARAMS["daily_bars_pump_max_items"] = max_items
            if slot is not None:
                mod.PARAMS["daily_bars_box_slot"] = slot
            if count is not None:
                mod.PARAMS["daily_bars_box_count"] = count
            ctx = _Ctx(payload)
            done = mod._daily_bars_pump(ctx, moment)
            emitted = sorted(
                up._parse_daily_bars_line(l)["code"]
                for l in self.logs if l.startswith("DAILY_BARS "))
            pump = [l for l in self.logs
                    if l.startswith("DAILY_BARS_PUMP ")][0]
            return done, emitted, pump, len(ctx.calls)

        d0, e0, p0, c0 = run_slot(0, 2)
        d1, e1, p1, c1 = run_slot(1, 2)
        self.assertEqual(e0, ["000001.SZ", "000003.SZ", "000005.SZ"])
        self.assertEqual(e1, ["000002.SZ", "000004.SZ", "000006.SZ"])
        self.assertEqual((d0, d1), (3, 3))
        self.assertEqual((c0, c1), (3, 3))
        self.assertIn("slot=0/2", p0)
        self.assertIn("slot=1/2", p1)
        self.assertEqual(sorted(e0 + e1),
                         ["%06d.SZ" % i for i in range(1, 7)])
        # max_items=1 with slot=1: cursor advances past non-slot items without
        # stalling and each round processes one in-slot item.
        emitted_all = []
        self._enable(copy.deepcopy(items))
        mod._STATE.pop("daily_bars_box", None)
        for _ in range(3):
            self.logs[:] = []
            d, e, p, c = run_slot(1, 2, max_items=1, reset=False)
            self.assertEqual(d, 1)
            self.assertEqual(c, 1)
            emitted_all.extend(e)
        self.assertEqual(emitted_all,
                         ["000002.SZ", "000004.SZ", "000006.SZ"])
        # Invalid/missing shard knobs fall back to legacy full processing.
        for slot, count in ((2, 2), (0, 0), (None, None)):
            d, e, p, c = run_slot(slot, count)
            self.assertEqual(len(e), 6, (slot, count))
            self.assertEqual(d, 6, (slot, count))
            self.assertIn("slot=-1/0", p)

    def test_repo_params_carry_pump_knobs(self):
        """The repo params JSON must carry the two static throughput knobs."""
        with open(os.path.join(REPO, "qmt_gateway", "local_executor_params.json"),
                  encoding="utf-8") as fh:
            params = json.load(fh)["params"]
        self.assertEqual(float(params["daily_bars_pump_budget_sec"]), 8.0)
        self.assertEqual(int(params["daily_bars_pump_max_items"]), 20)

    def test_fail_kinds_and_insufficient(self):
        mod = self.mod
        moment = datetime(2026, 12, 28, 10, 0)
        # qmt_error (both signatures raise)
        self._enable([{"code": "000521.SZ", "days": ["20261225"]}])
        ctx = _Ctx(raise_on_get=True)
        self.assertEqual(mod._daily_bars_pump(ctx, moment), 1)
        self.assertEqual(len(ctx.calls), 2)
        self.assertTrue(any("DAILY_BARS_FAIL code=000521.SZ day=- why=qmt_error" in l
                            for l in self.logs))
        self.assertIn("attempted=1", [l for l in self.logs
                                      if l.startswith("DAILY_BARS_PUMP ")][0])
        # retry in same process day is deduped via attempted
        self.now[0] += 5
        self.logs[:] = []
        self.assertEqual(mod._daily_bars_pump(ctx, moment), 0)
        self.assertEqual(len(ctx.calls), 2)

        # no_date_column
        mod._STATE.pop("daily_bars_box", None)
        self.logs[:] = []
        no_time = {"000521.SZ": {
            "open": [10.0], "high": [10.5], "low": [9.5],
            "close": [10.2], "volume": [100], "amount": [1000.0]}}
        ctx2 = _Ctx(no_time)
        self.assertEqual(mod._daily_bars_pump(ctx2, moment), 1)
        self.assertTrue(any("why=no_date_column" in l for l in self.logs))

        # empty (time column present, no row for needed day)
        mod._STATE.pop("daily_bars_box", None)
        self.logs[:] = []
        ctx3 = _Ctx(_payload_of(_day_rows(("20261224",))))
        self.assertEqual(mod._daily_bars_pump(ctx3, moment), 1)
        self.assertTrue(any("DAILY_BARS_FAIL code=000521.SZ day=- why=empty" in l
                            for l in self.logs))

        # insufficient: one of two needed days present
        mod._STATE.pop("daily_bars_box", None)
        self.logs[:] = []
        self._enable([{"code": "000521.SZ",
                       "days": ["20261224", "20261225"]}])
        ctx4 = _Ctx(_payload_of(_day_rows(("20261224",))))
        self.assertEqual(mod._daily_bars_pump(ctx4, moment), 1)
        self.assertTrue(any("DAILY_BARS_FAIL code=000521.SZ day=20261225 "
                            "why=insufficient" in l for l in self.logs))
        emitted = [l for l in self.logs if l.startswith("DAILY_BARS ")]
        self.assertEqual(len(emitted), 1)
        self.assertIn("ok=1 fail=0", [l for l in self.logs
                                      if l.startswith("DAILY_BARS_PUMP ")][0])

    def test_shares_per_lot_from_instrument_and_exception_swallowed(self):
        mod = self.mod
        moment = datetime(2026, 12, 28, 10, 0)
        self._enable([{"code": "000521.SZ", "days": ["20261225"]}])
        ctx = _Ctx(_payload_of(_day_rows(("20261225",))),
                   detail={"VolumeMultiple": 10})
        self.assertEqual(mod._daily_bars_pump(ctx, moment), 1)
        lines = [l for l in self.logs if l.startswith("DAILY_BARS ")]
        doc = up._parse_daily_bars_line(lines[0])
        self.assertAlmostEqual(doc["rows"][0]["volume"], 1000.0)
        # exception inside the leg is swallowed and warns once.
        mod._STATE.pop("daily_bars_box", None)
        mod._STATE["warned"] = {}
        orig_fetch = mod._daily_bars_fetch
        warns = []
        mod._warn_once = lambda key, text: warns.append((key, text))
        mod._daily_bars_fetch = lambda *a, **k: (_ for _ in ()).throw(
            RuntimeError("boom"))
        try:
            self.assertEqual(mod._daily_bars_pump(ctx, moment), 0)
        finally:
            mod._daily_bars_fetch = orig_fetch
        self.assertEqual(warns[0][0], "daily_bars_pump")

    # 盘外早退分支只对 outside_trading_session 放行 minute→daily 两泵且顺序固定。
    def test_run_round_outside_session_runs_minute_then_daily_pump(self):
        mod = self.mod
        ctx = _Ctx({})
        moment = datetime(2026, 12, 29, 9, 15)
        order = []
        p_legacy = mock.Mock()
        p_min = mock.Mock(side_effect=lambda c, m: order.append("minute"))
        p_day = mock.Mock(side_effect=lambda c, m: order.append("daily"))
        with mock.patch.object(mod, "_trade_session_ok", return_value=(False, "outside_trading_session")), \
                mock.patch.object(mod, "_pump_legacy_downloads", p_legacy), \
                mock.patch.object(mod, "_minute_bars_pump", p_min), \
                mock.patch.object(mod, "_daily_bars_pump", p_day):
            summary = mod.run_round(ctx, moment)
        self.assertEqual(order, ["minute", "daily"])
        p_min.assert_called_once_with(ctx, moment)
        p_day.assert_called_once_with(ctx, moment)
        p_legacy.assert_called_once_with(ctx)
        self.assertEqual(summary["reason"], "outside_trading_session")
        self.assertEqual(summary["placed"], [])
        self.assertEqual(summary["skipped"][0]["reason"], "outside_trading_session")
        self.assertEqual(ctx.calls, [])

    # 开盘前真实行为腿：早退仍产出当日日线上传日志。
    def test_run_round_before_open_emits_daily_bars(self):
        mod = self.mod
        mod.PARAMS["session_windows"] = [["09:30", "11:30"], ["13:00", "14:52"]]
        mod.PARAMS["non_trading_weekdays"] = [5, 6]
        mod.PARAMS["closed_days"] = []
        mod.PARAMS["daily_bars_upload_enabled"] = True
        mod.PARAMS["daily_bars_need"] = {
            "day": "20261229", "basis": "front", "volume_unit": "share",
            "items": [{"code": "000521.SZ", "days": ["20261228"]}]}
        ctx = _Ctx(_payload_of(_day_rows(("20261228",))))
        moment = datetime(2026, 12, 29, 9, 15)
        summary = mod.run_round(ctx, moment)
        self.assertEqual(summary["reason"], "outside_trading_session")
        self.assertEqual(summary["placed"], [])
        self.assertTrue(any(l.startswith("DAILY_BARS v=1 src=qmt") for l in self.logs))
        self.assertTrue(any("DAILY_BARS_PUMP day=20261229 attempted=1 ok=1 fail=0 need=1" in l for l in self.logs))
        self.assertEqual(len(ctx.calls), 1)

    # 非交易日不得跑上传泵，仅保留 legacy 下载。
    def test_run_round_not_trading_day_skips_upload_pumps(self):
        mod = self.mod
        ctx = _Ctx({})
        moment = datetime(2026, 12, 27, 9, 15)
        p_legacy = mock.Mock()
        p_min = mock.Mock()
        p_day = mock.Mock()
        with mock.patch.object(mod, "_trade_session_ok", return_value=(False, "not_trading_day")), \
                mock.patch.object(mod, "_pump_legacy_downloads", p_legacy), \
                mock.patch.object(mod, "_minute_bars_pump", p_min), \
                mock.patch.object(mod, "_daily_bars_pump", p_day):
            summary = mod.run_round(ctx, moment)
        self.assertFalse(p_min.called)
        self.assertFalse(p_day.called)
        p_legacy.assert_called_once_with(ctx)
        self.assertEqual(summary["reason"], "not_trading_day")

    # 时钟不可用时两泵均不得运行。
    def test_run_round_clock_unavailable_skips_upload_pumps(self):
        mod = self.mod
        ctx = _Ctx({})
        moment = datetime(2026, 12, 29, 9, 15)
        p_legacy = mock.Mock()
        p_min = mock.Mock()
        p_day = mock.Mock()
        with mock.patch.object(mod, "_trade_session_ok", return_value=(False, "clock_unavailable")), \
                mock.patch.object(mod, "_pump_legacy_downloads", p_legacy), \
                mock.patch.object(mod, "_minute_bars_pump", p_min), \
                mock.patch.object(mod, "_daily_bars_pump", p_day):
            summary = mod.run_round(ctx, moment)
        self.assertFalse(p_min.called)
        self.assertFalse(p_day.called)
        p_legacy.assert_called_once_with(ctx)
        self.assertEqual(summary["reason"], "clock_unavailable")

    # 交易时段配置缺失时保守跳过上传泵。
    def test_run_round_session_windows_missing_skips_upload_pumps(self):
        mod = self.mod
        ctx = _Ctx({})
        moment = datetime(2026, 12, 29, 9, 15)
        p_legacy = mock.Mock()
        p_min = mock.Mock()
        p_day = mock.Mock()
        with mock.patch.object(mod, "_trade_session_ok", return_value=(False, "session_windows_missing")), \
                mock.patch.object(mod, "_pump_legacy_downloads", p_legacy), \
                mock.patch.object(mod, "_minute_bars_pump", p_min), \
                mock.patch.object(mod, "_daily_bars_pump", p_day):
            summary = mod.run_round(ctx, moment)
        self.assertFalse(p_min.called)
        self.assertFalse(p_day.called)
        p_legacy.assert_called_once_with(ctx)
        self.assertEqual(summary["reason"], "session_windows_missing")

    # 两泵各自独立异常捕获，任一抛异常不影响另一泵及 summary 返回。
    def test_run_round_outside_session_pump_exception_is_swallowed(self):
        mod = self.mod
        ctx = _Ctx({})
        moment = datetime(2026, 12, 29, 9, 15)
        p_legacy = mock.Mock()
        p_day = mock.Mock()
        with mock.patch.object(mod, "_trade_session_ok", return_value=(False, "outside_trading_session")), \
                mock.patch.object(mod, "_pump_legacy_downloads", p_legacy), \
                mock.patch.object(mod, "_minute_bars_pump", side_effect=RuntimeError("m")), \
                mock.patch.object(mod, "_daily_bars_pump", p_day):
            summary = mod.run_round(ctx, moment)
        self.assertTrue(p_day.called)
        self.assertEqual(summary["reason"], "outside_trading_session")
        self.assertEqual(summary["placed"], [])
        p_min = mock.Mock()
        with mock.patch.object(mod, "_trade_session_ok", return_value=(False, "outside_trading_session")), \
                mock.patch.object(mod, "_pump_legacy_downloads", p_legacy), \
                mock.patch.object(mod, "_minute_bars_pump", p_min), \
                mock.patch.object(mod, "_daily_bars_pump", side_effect=RuntimeError("d")):
            summary = mod.run_round(ctx, moment)
        self.assertTrue(p_min.called)
        self.assertEqual(summary["reason"], "outside_trading_session")
        self.assertEqual(summary["placed"], [])

    def test_run_round_order_and_sandbox_negative_lock(self):
        mod = self.mod
        src = open(mod.__file__, encoding="utf-8").read()
        rr = src[src.index("def run_round("):]
        self.assertLess(rr.index("_minute_bars_pump(ContextInfo, moment)"),
                        rr.index("_daily_bars_pump(ContextInfo, moment)"))
        start = src.index("def _daily_bars_valid_day8(")
        end = src.index("def _hist_bars(")
        block = src[start:end]
        for token in ("import ", "urllib", "open(", "socket", "subprocess",
                      "requests", "os."):
            self.assertNotIn(token, block, token)
        block.encode("ascii")
        # 早退分支泵顺序与异常隔离负锁（独立异常捕获，避免配方外的异常逃逸）
        idx = rr.index("_daily_bars_pump(ContextInfo, moment)")
        self.assertIn("except Exception", rr[idx:idx + 160])
        i_not = rr.index("if not allowed:")
        i_reason = rr.index('summary["reason"] = why', i_not)
        early = rr[i_not:i_reason]
        for tok in ("_pump_legacy_downloads(ContextInfo)",
                    "if why == \"outside_trading_session\":",
                    "_minute_bars_pump(ContextInfo, moment)",
                    "_daily_bars_pump(ContextInfo, moment)"):
            self.assertIn(tok, early)
        self.assertLess(early.index("_minute_bars_pump(ContextInfo, moment)"),
                        early.index("_daily_bars_pump(ContextInfo, moment)"))
        self.assertNotIn("passorder(", early)
        self.assertNotIn("cancel(", early)
        self.assertIn("allowed, why = _trade_session_ok(moment)", rr)
        self.assertIn("return summary", rr)
        self.assertEqual(rr.count("if why == \"outside_trading_session\":"), 1)


if __name__ == "__main__":
    unittest.main()
