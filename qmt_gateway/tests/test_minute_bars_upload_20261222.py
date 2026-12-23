# test_minute_bars_upload_20261222.py -- P4 box 1m->5m upload + uplink outbox.
#
# Pure ASCII on purpose (lives next to sandbox artifact tests).
# Covers:
#   1) 1m->5m aggregation (start/end timestamp conventions, 48 bars/day,
#      lunch break, incomplete bucket dropped, UTC+8 wall clock labels);
#   2) MINUTE_BARS log encode/parse roundtrip, chunking, ASCII, line length;
#   3) strategy pump gating: disabled -> zero fetch/log/event; enabled ->
#      fetches once per code per round, skips future days, emits past days
#      once, today incrementally by completed-bar count, never raises;
#   4) report_uplink minute_bars scanner/cursor/outbox: incremental cursor,
#      no-marker advance, incomplete line waits, rotation/truncation,
#      malformed dropped, 48KB/64-row split, per-run cap, retry keeps cursor
#      and persists outbox, next process resumes outbox and advances cursor,
#      sent hashes suppress duplicates.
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


DAY = "20261222"
MOMENT = datetime(2026, 12, 22, 10, 0)


def _minutes(convention):
    if convention == "start":
        morning = list(range(570, 690))
        afternoon = list(range(780, 900))
    else:
        morning = list(range(571, 691))
        afternoon = list(range(781, 901))
    return morning + afternoon


# Build synthetic 1m rows for aggregation tests.
def _make_rows(day=DAY, convention="start", drop=(), limit=None):
    rows = []
    for idx, minute in enumerate(_minutes(convention)):
        if idx in drop:
            continue
        if limit is not None and idx >= limit:
            break
        hh, mm = divmod(minute, 60)
        base = 10.0 + idx * 0.01
        rows.append({
            "ts": "%s%02d%02d00" % (day, hh, mm),
            "open": base,
            "high": base + 0.02,
            "low": base - 0.02,
            "close": base + 0.005,
            "volume": 100 + idx,
            "amount": 1000 + idx * 10,
        })
    return rows


def _payload_of(rows):
    entry = {
        "stime": [r["ts"] for r in rows],
        "open": [r["open"] for r in rows],
        "high": [r["high"] for r in rows],
        "low": [r["low"] for r in rows],
        "close": [r["close"] for r in rows],
        "volume": [r["volume"] for r in rows],
        "amount": [r["amount"] for r in rows],
    }
    return {"000521.SZ": entry}


class _Ctx(object):
    def __init__(self, payload=None, raise_on_get=False):
        self.payload = payload
        self.raise_on_get = raise_on_get
        self.calls = []

    def get_market_data_ex(self, *args, **kwargs):
        self.calls.append((args, kwargs))
        if self.raise_on_get:
            raise RuntimeError("boom")
        if callable(self.payload):
            return self.payload(args, kwargs)
        return self.payload


class MinuteBarsPureTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_minute_bars")

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def test_aggregate_start_convention_48_bars(self):
        mod = self.mod
        rows = _make_rows()
        bars = mod._minute_bars_aggregate_5m(rows, DAY)
        self.assertEqual(len(bars), 48)
        self.assertEqual(bars[0][0], "09:35")
        self.assertEqual(bars[23][0], "11:30")
        self.assertEqual(bars[24][0], "13:05")
        self.assertEqual(bars[-1][0], "15:00")
        # 09:35 bucket = rows 0..4 (start convention)
        chunk = rows[:5]
        self.assertAlmostEqual(bars[0][1], chunk[0]["open"], places=6)
        self.assertAlmostEqual(bars[0][2], max(r["high"] for r in chunk), places=6)
        self.assertAlmostEqual(bars[0][3], min(r["low"] for r in chunk), places=6)
        self.assertAlmostEqual(bars[0][4], chunk[-1]["close"], places=6)
        self.assertAlmostEqual(bars[0][5], sum(r["volume"] for r in chunk), places=6)
        self.assertAlmostEqual(bars[0][6], sum(r["amount"] for r in chunk), places=6)
        # Lunch break: 11:30 and 13:05 are separate buckets
        labels = [b[0] for b in bars]
        self.assertIn("11:30", labels)
        self.assertIn("13:05", labels)
        self.assertNotIn("11:35", labels)

    def test_aggregate_end_convention_48_bars(self):
        mod = self.mod
        rows = _make_rows(convention="end")
        bars = mod._minute_bars_aggregate_5m(rows, DAY)
        self.assertEqual(len(bars), 48)
        self.assertEqual(bars[0][0], "09:35")
        self.assertEqual(bars[-1][0], "15:00")
        chunk = rows[:5]  # 09:31..09:35
        self.assertAlmostEqual(bars[0][1], chunk[0]["open"], places=6)
        self.assertAlmostEqual(bars[0][4], chunk[-1]["close"], places=6)

    def test_incomplete_bucket_dropped_and_wrong_day_ignored(self):
        mod = self.mod
        rows = _make_rows()
        rows = [r for i, r in enumerate(rows) if i != 2]
        bars = mod._minute_bars_aggregate_5m(rows, DAY)
        self.assertEqual(len(bars), 47)
        self.assertNotIn("09:35", [b[0] for b in bars])
        other = _make_rows(day="20261221")
        self.assertEqual(mod._minute_bars_aggregate_5m(other, DAY), [])
        # time-only rows are accepted for the requested day
        bare = [{"ts": r["ts"][8:] if len(r["ts"]) >= 12 else r["ts"],
                 "open": r["open"], "high": r["high"], "low": r["low"],
                 "close": r["close"], "volume": r["volume"],
                 "amount": r["amount"]} for r in _make_rows()]
        self.assertEqual(len(mod._minute_bars_aggregate_5m(bare, DAY)), 48)

    def test_aggregate_time_only_stamps(self):
        mod = self.mod
        rows = _make_rows()
        time_only = []
        for r in rows:
            stamp = r["ts"][8:12] + "00"
            nr = dict(r)
            nr["ts"] = stamp
            time_only.append(nr)
        self.assertEqual(len(mod._minute_bars_aggregate_5m(time_only, DAY)), 48)

    # Verify packed MINUTE_BARS lines are ASCII and parse back losslessly.
    def test_pack_and_parse_roundtrip_ascii(self):
        mod = self.mod
        bars = mod._minute_bars_aggregate_5m(_make_rows(), DAY)
        lines = mod._minute_bars_pack("000521.SZ", DAY, bars)
        self.assertEqual(len(lines), 2)
        self.assertTrue(lines[0].startswith("MINUTE_BARS v=1 code=000521.SZ day=%s scale=5 seq=1/2 data=" % DAY))
        self.assertTrue(lines[1].startswith("MINUTE_BARS v=1 code=000521.SZ day=%s scale=5 seq=2/2 data=" % DAY))
        parsed = []
        for line in lines:
            self.assertLess(len(line), 4096)
            line.encode("ascii")
            doc = up._parse_minute_bars_line("[local_strategy] " + line)
            self.assertIsNotNone(doc)
            self.assertEqual(doc["code"], "000521.SZ")
            self.assertEqual(doc["day"], DAY)
            self.assertEqual(doc["total"], 2)
            parsed.extend(doc["bars"])
        self.assertEqual(len(parsed), 48)
        self.assertEqual(parsed[0][0], "09:35")
        self.assertEqual(parsed[-1][0], "15:00")
        self.assertAlmostEqual(parsed[0][1], bars[0][1], places=4)
        self.assertAlmostEqual(parsed[0][6], bars[0][6], places=4)
        self.assertIsNone(up._parse_minute_bars_line("MINUTE_BARS v=1 code=BAD day=%s scale=5 seq=1/1 data=09:35,1,1,1,1,1,1" % DAY))
        self.assertIsNone(up._parse_minute_bars_line("MINUTE_BARS v=1 code=000521.SZ day=%s scale=5 seq=1/1 data=09:36,1,1,1,1,1,1" % DAY))

    def test_probe_line_format_ascii(self):
        mod = self.mod
        rows = _make_rows(limit=10)
        line = mod._minute_bars_probe_line("000521.SZ", rows)
        line.encode("ascii")
        self.assertTrue(line.startswith("MINUTE_PROBE v=1 code=000521.SZ period=1m dividend=none rows=10 "))
        self.assertIn("first=", line)
        self.assertIn("last=", line)
        self.assertIn("fields=open,high,low,close,volume,amount", line)


class MinuteBarsPumpTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_minute_bars_pump")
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
        self.now = [1797900000.0]
        mod._now_ts = lambda: self.now[0]

    def tearDown(self):
        mod = self.mod
        mod._log = self._orig_log
        mod._now_ts = self._orig_now
        mod._warn_once = self._orig_warn

    def _enable(self, need):
        mod = self.mod
        mod.PARAMS["minute_bars_upload_enabled"] = True
        mod.PARAMS["minute_bars_need"] = need
        mod.PARAMS["minute_bars_pump_max_items"] = 2
        mod.PARAMS["minute_bars_pump_budget_sec"] = 5.0
        mod.PARAMS["minute_bars_fetch_count"] = 7200

    def test_disabled_means_zero_fetch_zero_log(self):
        mod = self.mod
        mod.PARAMS["minute_bars_upload_enabled"] = False
        mod.PARAMS["minute_bars_need"] = {
            "items": [{"code": "000521.SZ", "days": [DAY]}]}
        ctx = _Ctx(_payload_of(_make_rows()))
        self.assertEqual(mod._minute_bars_pump(ctx, MOMENT), 0)
        self.assertEqual(ctx.calls, [])
        self.assertEqual(self.logs, [])
        self.assertNotIn("minute_bars_box", mod._STATE)

    def test_enabled_fetches_once_skips_future_emits_past(self):
        mod = self.mod
        past = "20261219"
        future = "20261223"
        self._enable({"items": [{"code": "000521.SZ", "days": [past, future]}]})
        rows = _make_rows(day=past)
        ctx = _Ctx(_payload_of(rows))
        self.assertEqual(mod._minute_bars_pump(ctx, MOMENT), 1)
        self.assertEqual(len(ctx.calls), 1)
        self.assertEqual(len([l for l in self.logs if l.startswith("MINUTE_PROBE")]), 1)
        bars_lines = [l for l in self.logs if l.startswith("MINUTE_BARS")]
        self.assertEqual(len(bars_lines), 2)
        self.assertNotIn(future, " ".join(self.logs))
        # second round: past day already emitted, future still skipped -> no fetch
        self.now[0] += 10
        self.logs[:] = []
        self.assertEqual(mod._minute_bars_pump(ctx, MOMENT), 0)
        self.assertEqual(len(ctx.calls), 1)
        self.assertEqual([l for l in self.logs if l.startswith("MINUTE_BARS")], [])

    def test_today_incremental_and_day_rollover(self):
        mod = self.mod
        self._enable({"items": [{"code": "000521.SZ", "days": [DAY]}]})
        ctx = _Ctx(_payload_of(_make_rows(convention="end", limit=10)))
        self.assertEqual(mod._minute_bars_pump(ctx, MOMENT), 1)
        today_lines = [l for l in self.logs if l.startswith("MINUTE_BARS")]
        self.assertEqual(len(today_lines), 1)
        self.assertEqual(len(up._parse_minute_bars_line(today_lines[0])["bars"]), 2)
        # within cooldown -> no fetch
        self.now[0] += 5
        self.assertEqual(mod._minute_bars_pump(ctx, MOMENT), 0)
        self.assertEqual(len(ctx.calls), 1)
        # after cooldown, more completed bars -> emits updated full snapshot
        self.now[0] += 60
        ctx.payload = _payload_of(_make_rows(convention="end", limit=15))
        self.logs[:] = []
        self.assertEqual(mod._minute_bars_pump(ctx, MOMENT), 1)
        today_lines = [l for l in self.logs if l.startswith("MINUTE_BARS")]
        self.assertEqual(len(today_lines), 1)
        self.assertEqual(len(up._parse_minute_bars_line(today_lines[0])["bars"]), 3)
        # no change -> no new log
        self.now[0] += 60
        self.logs[:] = []
        self.assertEqual(mod._minute_bars_pump(ctx, MOMENT), 1)
        self.assertEqual([l for l in self.logs if l.startswith("MINUTE_BARS")], [])
        # day rollover resets process-day state
        next_day = datetime(2026, 12, 23, 10, 0)
        mod._minute_bars_pump(_Ctx(_payload_of(_make_rows(day="20261223", limit=5))), next_day)
        self.assertEqual(mod._STATE["minute_bars_box"]["day"], "20261223")

    def test_rotation_between_codes_and_exception_swallowed(self):
        mod = self.mod
        self._enable({"items": [
            {"code": "000521.SZ", "days": [DAY]},
            {"code": "600000.SH", "days": ["20261219"]},
        ]})

        def payload(args, kwargs):
            qcode = args[1][0] if len(args) > 1 and args[1] else ""
            if "600000" in qcode:
                return {"600000.SH": _payload_of(_make_rows(day="20261219"))["000521.SZ"]}
            return _payload_of(_make_rows(limit=5))

        ctx = _Ctx(payload)
        mod.PARAMS["minute_bars_pump_max_items"] = 1
        mod._minute_bars_pump(ctx, MOMENT)
        self.assertEqual(len(ctx.calls), 1)
        # one code per round rotates cursor; second round picks the other code
        mod._minute_bars_pump(ctx, MOMENT)
        self.assertEqual(len(ctx.calls), 2)
        self._enable({"items": [
            {"code": "000521.SZ", "days": ["20261219"]},
            {"code": "600000.SH", "days": ["20261218"]},
        ]})
        mod.PARAMS["minute_bars_pump_max_items"] = 1
        ctx2 = _Ctx(_payload_of(_make_rows(day="20261219")))
        self.assertEqual(mod._minute_bars_pump(ctx2, MOMENT), 1)
        self.assertEqual(len(ctx2.calls), 1)
        # exception inside fetch/aggregate never raises into run_round
        self.logs[:] = []
        mod._warn_once = self._orig_warn
        bad = _Ctx(raise_on_get=True)
        self.assertEqual(mod._minute_bars_pump(bad, MOMENT), 1)
        self.assertEqual(len(bad.calls), 2)

    def test_budget_stops_before_fetch(self):
        mod = self.mod
        self._enable({"items": [{"code": "000521.SZ", "days": ["20261219"]}]})
        mod.PARAMS["minute_bars_pump_budget_sec"] = 0.5
        calls = {"n": 0}

        def now():
            calls["n"] += 1
            return 0.0 if calls["n"] == 1 else 100.0

        mod._now_ts = now
        ctx = _Ctx(_payload_of(_make_rows(day="20261219")))
        self.assertEqual(mod._minute_bars_pump(ctx, MOMENT), 0)
        self.assertEqual(ctx.calls, [])


class _RecordOpener(object):
    def __init__(self, statuses=None):
        self.statuses = list(statuses or [])
        self.bodies = []

    def __call__(self, url, token, body):
        self.bodies.append(json.loads(body.decode("utf-8")))
        if self.statuses:
            status = self.statuses.pop(0)
            if isinstance(status, Exception):
                raise status
            return status
        return 200


# End-to-end uplink scanner, batching and outbox retry tests.
class MinuteBarsUplinkTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = self.tmp.name
        self.qmt = os.path.join(self.root, "QMT")
        self.log_dir = os.path.join(self.qmt, "userdata", "log")
        os.makedirs(self.log_dir)
        self.strategy = os.path.join(self.qmt, "python", "installed.py")
        os.makedirs(os.path.dirname(self.strategy))
        with open(self.strategy, "w", encoding="utf-8") as fh:
            fh.write('STRATEGY_VERSION = "vtest"\n')
        self.log = os.path.join(self.log_dir, "XtClient_FormulaOutput_20261222.log")
        self.cfg = os.path.join(self.root, "config.xt.json")
        with open(self.cfg, "w", encoding="utf-8") as fh:
            json.dump({"token": "fake", "user_id": "u_test",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_strategy_file": self.strategy,
                       "uplink_state_dir": self.root}, fh)
        self.cursor_path = os.path.join(self.root, up.MINUTE_BARS_CURSOR_NAME)
        self.outbox_path = os.path.join(self.root, up.MINUTE_BARS_OUTBOX_NAME)

    def _client(self, opener=None, now=1797900000.0):
        return up.ReportUplink(self.cfg, now_fn=lambda: now,
                               opener=opener or _RecordOpener())

    def _line(self, code, day, bars, seq=1, total=1):
        body = ";".join(
            "%s,%.2f,%.2f,%.2f,%.2f,%.0f,%.0f" % (
                b[0], b[1], b[2], b[3], b[4], b[5], b[6]) for b in bars)
        return "MINUTE_BARS v=1 code=%s day=%s scale=5 seq=%d/%d data=%s" % (
            code, day, seq, total, body)

    def _lines(self, code, day, bars):
        chunks = [bars[i:i + 24] for i in range(0, len(bars), 24)] or [[]]
        total = len(chunks)
        return [self._line(code, day, chunk, idx + 1, total)
                for idx, chunk in enumerate(chunks)]

    def _bars(self, n=1):
        out = []
        minutes = list(range(575, 691, 5)) + list(range(785, 901, 5))
        for i in range(min(int(n), len(minutes))):
            minute = minutes[i]
            hh, mm = divmod(minute, 60)
            out.append(("%02d:%02d" % (hh, mm), 10.0 + i * 0.01,
                        10.05 + i * 0.01, 9.95 + i * 0.01,
                        10.02 + i * 0.01, 100 + i, 1000 + i))
        return out

    def _write(self, text, mode="w"):
        with open(self.log, mode, encoding="utf-8") as fh:
            fh.write(text)

    # Verify emitted event shape and cursor advancement on a clean log.
    def test_build_event_shape_and_cursor(self):
        bars = self._bars(48)
        lines = [self._line("000521.SZ", DAY, bars[:24], 1, 2),
                 self._line("000521.SZ", DAY, bars[24:], 2, 2)]
        self._write("noise\n[local_strategy] " + lines[0] + "\n[local_strategy] " + lines[1] + "\n")
        opener = _RecordOpener()
        client = self._client(opener)
        events = client.build_events(types=["minute_bars"])
        self.assertEqual(len(events), 1)
        ev = events[0]
        self.assertEqual(set(ev.keys()),
                         {"type", "user_id", "scale", "strategy_version", "rows"})
        self.assertEqual(ev["type"], "minute_bars")
        self.assertEqual(ev["scale"], 5)
        self.assertEqual(ev["strategy_version"], "vtest")
        self.assertEqual(len(ev["rows"]), 1)
        self.assertEqual(set(ev["rows"][0].keys()), {"code", "day", "bars"})
        self.assertEqual(len(ev["rows"][0]["bars"]), 48)
        self.assertEqual(ev["rows"][0]["bars"][0][0], "09:35")
        self.assertFalse(os.path.exists(self.cursor_path))
        report = client.run_once(types=["minute_bars"])
        self.assertEqual(report["sent"], 1)
        self.assertEqual(len(opener.bodies), 1)
        self.assertTrue(os.path.exists(self.cursor_path))
        state = json.load(open(self.cursor_path, encoding="utf-8"))
        self.assertEqual(state["log_path"], self.log)
        self.assertGreater(state["offset"], 0)
        self.assertNotIn("token", json.dumps(state))
        if os.name != "nt":
            self.assertEqual(os.stat(self.cursor_path).st_mode & 0o777, 0o600)
        # second run: nothing new, cursor unchanged
        opener2 = _RecordOpener()
        client2 = self._client(opener2)
        report2 = client2.run_once(types=["minute_bars"])
        self.assertEqual(report2["sent"], 0)
        self.assertEqual(opener2.bodies, [])

    def test_no_marker_advances_cursor(self):
        self._write("hello\nworld\n")
        opener = _RecordOpener()
        client = self._client(opener)
        report = client.run_once(types=["minute_bars"])
        self.assertEqual(report["sent"], 0)
        state = json.load(open(self.cursor_path, encoding="utf-8"))
        self.assertEqual(state["offset"], os.path.getsize(self.log))
        self._write("[local_strategy] " + self._line("000521.SZ", DAY, self._bars(1)) + "\n", "a")
        opener2 = _RecordOpener()
        client2 = self._client(opener2)
        report2 = client2.run_once(types=["minute_bars"])
        self.assertEqual(report2["sent"], 1)
        self.assertEqual(len(opener2.bodies), 1)

    # An incomplete trailing line must wait until a newline arrives.
    def test_incomplete_line_waits_for_newline(self):
        line = "[local_strategy] " + self._line("000521.SZ", DAY, self._bars(1)) + "\n"
        self._write("prefix\n" + line[:-1])
        opener = _RecordOpener()
        client = self._client(opener)
        report = client.run_once(types=["minute_bars"])
        self.assertEqual(report["sent"], 0)
        state = json.load(open(self.cursor_path, encoding="utf-8"))
        self.assertEqual(state["offset"], len("prefix\n"))
        self._write("\n", "a")
        opener2 = _RecordOpener()
        client2 = self._client(opener2)
        report2 = client2.run_once(types=["minute_bars"])
        self.assertEqual(report2["sent"], 1)
        self.assertEqual(len(opener2.bodies), 1)

    def test_rotation_and_truncation_resets_start(self):
        self._write("[local_strategy] " + self._line("000521.SZ", "20261219",
                                                    self._bars(10)) + "\n")
        opener = _RecordOpener()
        self._client(opener).run_once(types=["minute_bars"])
        self.assertEqual(len(opener.bodies), 1)
        # rotate: new file smaller than old cursor offset
        self._write("[local_strategy] " + self._line("000521.SZ", DAY,
                                                    self._bars(1)) + "\n")
        opener2 = _RecordOpener()
        report2 = self._client(opener2).run_once(types=["minute_bars"])
        self.assertEqual(report2["sent"], 1)
        self.assertEqual(opener2.bodies[0]["rows"][0]["day"], DAY)
        self.assertEqual(len(opener2.bodies[0]["rows"][0]["bars"]), 1)

    def test_malformed_line_dropped_and_cursor_advances(self):
        good = "[local_strategy] " + self._line("000521.SZ", DAY, self._bars(1)) + "\n"
        bad = "MINUTE_BARS v=1 code=BAD day=%s scale=5 seq=1/1 data=09:35,1,1,1,1,1,1\n" % DAY
        self._write(bad + good)
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["minute_bars"])
        self.assertEqual(report["sent"], 1)
        state = json.load(open(self.cursor_path, encoding="utf-8"))
        self.assertEqual(state["offset"], os.path.getsize(self.log))

    # Oversized payload batches must split into bounded events.
    def test_size_split_into_bounded_events(self):
        lines = []
        for i in range(25):
            code = "%06d.SZ" % (i + 1)
            for ln in self._lines(code, DAY, self._bars(48)):
                lines.append("[local_strategy] " + ln + "\n")
        self._write("".join(lines))
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["minute_bars"])
        self.assertGreaterEqual(report["sent"], 2)
        total_rows = 0
        for body in opener.bodies:
            raw = json.dumps(body, ensure_ascii=True, separators=(",", ":")).encode("utf-8")
            self.assertLessEqual(len(raw), up.MINUTE_BARS_MAX_EVENT_BYTES)
            self.assertLessEqual(len(body["rows"]), up.MINUTE_BARS_MAX_ROWS_PER_EVENT)
            bars = sum(len(r["bars"]) for r in body["rows"])
            self.assertLessEqual(bars, up.MINUTE_BARS_MAX_BARS_PER_EVENT)
            total_rows += len(body["rows"])
        self.assertEqual(total_rows, 25)

    # Per-run event cap is honored and the next run drains remaining bars.
    def test_per_run_cap_and_next_run_converges(self):
        lines = []
        for i in range(25):
            code = "%06d.SZ" % (i + 1)
            for ln in self._lines(code, DAY, self._bars(48)):
                lines.append("[local_strategy] " + ln + "\n")
        self._write("".join(lines))
        old_cap = up.MINUTE_BARS_MAX_EVENTS_PER_RUN
        up.MINUTE_BARS_MAX_EVENTS_PER_RUN = 1
        try:
            opener1 = _RecordOpener()
            client = self._client(opener1)
            report1 = client.run_once(types=["minute_bars"])
            self.assertEqual(report1["sent"], 1)
            opener2 = _RecordOpener()
            client2 = self._client(opener2)
            report2 = client2.run_once(types=["minute_bars"])
            self.assertEqual(report2["sent"], 1)
            codes = set()
            for body in opener1.bodies + opener2.bodies:
                for row in body["rows"]:
                    codes.add(row["code"])
            self.assertEqual(len(codes), 25)
        finally:
            up.MINUTE_BARS_MAX_EVENTS_PER_RUN = old_cap

    def test_retry_keeps_cursor_and_outbox_persists(self):
        self._write("[local_strategy] " + self._line("000521.SZ", DAY,
                                                    self._bars(2)) + "\n")
        opener1 = _RecordOpener(statuses=[503])
        client = self._client(opener1)
        report = client.run_once(types=["minute_bars"])
        self.assertEqual(report["retry"], 1)
        self.assertEqual(report["sent"], 0)
        self.assertFalse(os.path.exists(self.cursor_path))
        self.assertTrue(os.path.exists(self.outbox_path))
        outbox = json.load(open(self.outbox_path, encoding="utf-8"))
        self.assertEqual(len(outbox["events"]), 1)
        self.assertEqual(len(opener1.bodies), 1)
        # new process resumes outbox and advances cursor after success
        opener2 = _RecordOpener()
        client2 = self._client(opener2)
        report2 = client2.run_once(types=["minute_bars"])
        self.assertEqual(report2["sent"], 1)
        self.assertEqual(len(opener2.bodies), 1)
        self.assertTrue(os.path.exists(self.cursor_path))
        self.assertEqual(json.load(open(self.cursor_path, encoding="utf-8"))["offset"],
                         os.path.getsize(self.log))
        outbox2 = json.load(open(self.outbox_path, encoding="utf-8"))
        self.assertEqual(outbox2["events"], [])
        # third process: no resend
        opener3 = _RecordOpener()
        report3 = self._client(opener3).run_once(types=["minute_bars"])
        self.assertEqual(report3["sent"], 0)
        self.assertEqual(opener3.bodies, [])

    # Outbox overflow drops the oldest entries and records a counter.
    def test_outbox_overflow_drops_oldest(self):
        old_max = up.MINUTE_BARS_OUTBOX_MAX
        up.MINUTE_BARS_OUTBOX_MAX = 2
        try:
            client = self._client()
            for i in range(3):
                ev = up._minute_bars_event_for_rows(
                    "u_test", "vtest",
                    [{"code": "%06d.SZ" % (i + 1), "day": DAY,
                      "bars": [["09:35", 1.0, 1.0, 1.0, 1.0, 1.0, 1.0]]}])
                client._minute_bars_append_outbox(ev, [])
            self.assertEqual(len(client._minute_bars_outbox), 2)
            self.assertEqual(client.stats.get("minute_outbox_drop"), 1)
            codes = [e["event"]["rows"][0]["code"] for e in client._minute_bars_outbox]
            self.assertEqual(codes, ["000002.SZ", "000003.SZ"])
        finally:
            up.MINUTE_BARS_OUTBOX_MAX = old_max

    def test_types_excluding_minute_bars_sends_nothing(self):
        self._write("[local_strategy] " + self._line("000521.SZ", DAY,
                                                    self._bars(1)) + "\n")
        opener = _RecordOpener()
        client = self._client(opener)
        report = client.run_once(types=["sell_obs_snapshot"])
        self.assertEqual(report["sent"], 0)
        self.assertEqual(opener.bodies, [])
        self.assertFalse(os.path.exists(self.cursor_path))
        self.assertFalse(os.path.exists(self.outbox_path))


class HotReloadMinuteBarsWiringTest(unittest.TestCase):
    """P4 wiring: account switch, minute_bars_need bake, vwap export DB split."""

    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self._env_saved = {k: os.environ.get(k) for k in (
            "CARRIER_BUILD_DIR", "QUANT_DATA_DIR", "LIVE_DB", "HOTRELOAD_DB",
            "ACCOUNT_UID", "EXPORT_MINUTE_BARS_NEED_BIN", "EXPORT_VWAP_CURVES_BIN",
            "HOTRELOAD_STATE", "CARRIER_OUT_DIR", "ARG_LOG")}
        self.addCleanup(self._restore_env)
        build = os.path.join(self.tmp, "carrier_build")
        os.makedirs(os.path.join(build, "qmt_gateway"), exist_ok=True)
        data = os.path.join(self.tmp, "data")
        os.makedirs(data, exist_ok=True)
        self.arg_log = os.path.join(self.tmp, "args.log")
        fake = os.path.join(self.tmp, "fake_export.py")
        with open(fake, "w", encoding="utf-8") as fh:
            # 写假导出脚本：按环境变量 ARG_LOG 记录命令行参数，并按程序名产出对应共享文档。
            fh.write(
                # 假脚本正文：记录 argv 并输出 minute_bars_need 或 vwap_pullback_curves 共享文档。
                "#!/usr/bin/env python3\n"
                # 假脚本正文（续）：导入依赖并按参数产出共享文档。
                "import json, os, sys\n"
                "argv = sys.argv[1:]\n"
                "with open(os.environ['ARG_LOG'], 'a', encoding='utf-8') as fh:\n"
                "    fh.write(json.dumps(argv) + '\\n')\n"
                "def val(name):\n"
                "    return argv[argv.index(name) + 1] if name in argv else ''\n"
                "day = val('--day')\n"
                "out = val('--out')\n"
                "if 'minute_bars_need' in os.path.basename(sys.argv[0]):\n"
                "    doc = {'day': day, 'generated_at': '2026-12-22T02:00:00+00:00',\n"
                "           'max_codes': 200, 'items': [{'code': '600000.SH', 'days': [day]}]}\n"
                "else:\n"
                "    doc = {'day': day, 'max_bar_day': day, 'stale': False, 'curves': {'600000.SH': {\n"
                "        'cells': {}, 'cell_samples': {}, 'bucket_pooled': {},\n"
                "        'bucket_samples': {}, 'all': 0.6, 'all_samples': 100, 'has_all': True}}}\n"
                "with open(out, 'w', encoding='utf-8') as fh:\n"
                "    json.dump(doc, fh)\n")
        need_bin = os.path.join(self.tmp, "fake_minute_bars_need")
        vwap_bin = os.path.join(self.tmp, "fake_vwap_export")
        shutil.copyfile(fake, need_bin)
        shutil.copyfile(fake, vwap_bin)
        os.chmod(need_bin, 0o755)
        os.chmod(vwap_bin, 0o755)
        os.environ["CARRIER_BUILD_DIR"] = build
        os.environ["QUANT_DATA_DIR"] = data
        os.environ["LIVE_DB"] = os.path.join(self.tmp, "live.db")
        os.environ["HOTRELOAD_DB"] = os.path.join(self.tmp, "trading.db")
        os.environ["ACCOUNT_UID"] = "u_admin_test"
        os.environ["EXPORT_MINUTE_BARS_NEED_BIN"] = need_bin
        os.environ["EXPORT_VWAP_CURVES_BIN"] = vwap_bin
        os.environ["HOTRELOAD_STATE"] = os.path.join(self.tmp, "state.sha")
        os.environ["CARRIER_OUT_DIR"] = os.path.join(self.tmp, "out")
        os.environ["ARG_LOG"] = self.arg_log
        spec = importlib.util.spec_from_file_location(
            "hotreload_minute_wiring_%d" % id(self.tmp),
            os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py"))
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        self.mod = mod
        # Keep deterministic static paths inside the temp tree.
        mod.HOTRELOAD_DB = os.environ["HOTRELOAD_DB"]
        mod.LIVE_DB = os.environ["LIVE_DB"]
        mod.SHARED_DOC_PATH = os.path.join(self.tmp, "shared.json")
        with open(mod.SHARED_DOC_PATH, "w", encoding="utf-8") as fh:
            json.dump({"params": {}}, fh)

    def _restore_env(self):
        for k, v in self._env_saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v

    def _arg_lines(self):
        if not os.path.exists(self.arg_log):
            return []
        with open(self.arg_log, encoding="utf-8") as fh:
            return [json.loads(x) for x in fh if x.strip()]

    def test_account_switch_owner_only(self):
        mod = self.mod
        self.assertTrue(mod.minute_bars_upload_enabled_for_account(
            mod.DEFAULT_ACCOUNT_UID))
        self.assertFalse(mod.minute_bars_upload_enabled_for_account("u_facai"))
        self.assertIn('minute_bars_upload_enabled_for_account(ACCOUNT_UID)',
                      open(mod.__file__, encoding="utf-8").read())

    def test_minute_bars_need_bake_and_cache_and_args(self):
        mod = self.mod
        now = datetime(2026, 12, 22, 2, 0, 0)
        doc = mod.bake_minute_bars_need(DAY, codes=["600000"], now=now)
        self.assertEqual(doc["day"], DAY)
        self.assertEqual(doc["items"][0]["code"], "600000.SH")
        args = self._arg_lines()
        self.assertEqual(len(args), 1)
        argv = args[0]
        self.assertEqual(argv[argv.index("--db") + 1], mod.HOTRELOAD_DB)
        self.assertEqual(argv[argv.index("--holdings-db") + 1], mod.LIVE_DB)
        self.assertEqual(argv[argv.index("--day") + 1], DAY)
        self.assertIn("600000", argv[argv.index("--codes") + 1])
        # Cache within 10 minutes: second call must not spawn the binary again.
        doc2 = mod.bake_minute_bars_need(DAY, codes=["600000"], now=now)
        self.assertEqual(doc2["items"], doc["items"])
        self.assertEqual(len(self._arg_lines()), 1)

    def test_vwap_export_reads_research_db_with_holdings_split(self):
        mod = self.mod
        doc = mod.bake_vwap_pullback_curves(DAY)
        self.assertEqual(doc["day"], DAY)
        argv = self._arg_lines()[-1]
        self.assertEqual(argv[argv.index("--db") + 1], mod.HOTRELOAD_DB)
        self.assertEqual(argv[argv.index("--holdings-db") + 1], mod.LIVE_DB)

    # 共享产物稳定摘要必须剔除 built_at/generated_at 等易变时间戳，否则共享产物一变就会被 NOTHING_TO_DO 拦住。
    def test_shared_runtime_digest_ignores_volatile_timestamps(self):
        mod = self.mod
        need_a = {"day": DAY, "generated_at": "2026-12-22T01:00:00+00:00",
                  "max_codes": 200,
                  "items": [{"code": "600000.SH", "days": [DAY]}]}
        need_b = dict(need_a, generated_at="2026-12-22T01:10:00+00:00")
        need_c = dict(need_a, items=[])
        self.assertEqual(
            mod.shared_runtime_digest("minute_bars_need", need_a),
            mod.shared_runtime_digest("minute_bars_need", need_b))
        self.assertNotEqual(
            mod.shared_runtime_digest("minute_bars_need", need_a),
            mod.shared_runtime_digest("minute_bars_need", need_c))
        cur_a = {"day": DAY, "max_bar_day": "20261221", "stale": False,
                 "built_at": "2026-12-22T01:00:00+00:00",
                 "curve_config_fp": "abc", "curves": {"600000.SH": {"all": 0.6}},
                 "missing": []}
        cur_b = dict(cur_a, built_at="2026-12-22T01:05:00+00:00")
        cur_c = dict(cur_a, curves={})
        self.assertEqual(
            mod.shared_runtime_digest("vwap_pullback_curves", cur_a),
            mod.shared_runtime_digest("vwap_pullback_curves", cur_b))
        self.assertNotEqual(
            mod.shared_runtime_digest("vwap_pullback_curves", cur_a),
            mod.shared_runtime_digest("vwap_pullback_curves", cur_c))


if __name__ == "__main__":
    unittest.main()


class MinuteBarsQmtShapeTest(unittest.TestCase):
    """Regression (2026-12-23 live): QMT 1m rows are bar-END plus a 09:30 row
    (241 rows/day) and fetch must request the stime column explicitly."""

    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        rc, out, path = _build(cls.dir)
        if rc != 0:
            raise AssertionError("sandbox build failed: %s" % out[-800:])
        cls.mod = _load(path, "sandbox_minute_bars_qmt")

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def test_qmt_real_day_shape_48_bars_with_0930_row(self):
        mod = self.mod
        rows = _make_rows(day=DAY, convention="end")
        # QMT live rows include an extra 09:30 stamp and omit 13:00.
        hh, mm = divmod(570, 60)
        rows.insert(0, {
            "ts": "%s%02d%02d00" % (DAY, hh, mm), "open": 9.5, "high": 9.6,
            "low": 9.4, "close": 9.55, "volume": 50, "amount": 475, })
        bars = mod._minute_bars_aggregate_5m(rows, DAY)
        self.assertEqual(len(bars), 48)
        self.assertEqual(bars[0][0], "09:35")
        self.assertEqual(bars[-1][0], "15:00")
        self.assertAlmostEqual(bars[0][1], 9.5, places=6)
        self.assertAlmostEqual(bars[0][5], 50 + sum(r["volume"] for r in rows[1:6]), places=6)

    def test_fetch_requests_stime_column(self):
        mod = self.mod
        payload = _payload_of(_make_rows())
        ctx = _Ctx(payload=payload)
        got = mod._minute_bars_fetch_1m(ctx, "000521.SZ", 20)
        self.assertIs(payload, got)
        self.assertTrue(ctx.calls)
        args = ctx.calls[0][0]
        self.assertIn("stime", args[0])
        rows = mod._minute_bars_rows_from_payload(got, "000521.SZ")
        self.assertGreater(len(rows), 0)
