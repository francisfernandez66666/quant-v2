# test_report_uplink_daily_20261228.py -- §DAILY-BARS-BOX uplink scanner/outbox.
#
# Pure ASCII. Covers:
#   1) DAILY_BARS line parser roundtrip and malformed rejection;
#   2) daily_bars event shape / source / validation / 256-row cap;
#   3) independent cursor + outbox files (never inside uplink_state.json);
#   4) incremental cursor, incomplete line wait, missing shard wait, 16-row
#      chunks, 256 rows / 48KB split, 8 events per run, retry outbox, next
#      process resume, only complete prefix advances cursor, sent-hash dedupe,
#      outbox overflow drop, malformed log line ignored;
#   5) backup events (hithink) appended to outbox with exception isolation
#      and QMT cursor untouched;
#   6) T8 default includes daily_bars, T10 explicit excludes it.
import datetime
import importlib.util
import json
import logging
import os
import shutil
import sys
import tempfile
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
GW_DIR = os.path.join(REPO, "qmt_gateway")
sys.path.insert(0, GW_DIR)

import report_uplink as up
import box_daily_backup

DAY = "20261222"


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


def _data(rows):
    return ";".join(
        "%s,%.4f,%.4f,%.4f,%.4f,%.1f,%.1f" % (
            r[0], r[1], r[2], r[3], r[4], r[5], r[6]) for r in rows)


def _line(code, batch, seq, total, rows, src="qmt", basis="front",
          vol_unit="share", version="1"):
    return ("DAILY_BARS v=%s src=%s code=%s basis=%s vol_unit=%s "
            "batch=%s seq=%d/%d data=%s") % (
        version, src, code, basis, vol_unit, batch, seq, total, _data(rows))


def _row(day=DAY, base=10.0):
    return (day, base, base + 0.5, base - 0.5, base + 0.2,
            1000.0 + base, 10250.0 + base)


def _rows(n, start=datetime.date(2024, 1, 1)):
    out = []
    d = start
    for i in range(n):
        day = d.strftime("%Y%m%d")
        b = 10.0 + (i % 20) * 0.1
        out.append((day, b, b + 0.5, b - 0.5, b + 0.2, 1000.0 + i,
                    100000.0 + i * 10000000000.12345))
        d = d + datetime.timedelta(days=1)
    return out


def _line_groups(code, batch, rows, chunk=16):
    chunks = [rows[i:i + chunk] for i in range(0, len(rows), chunk)]
    total = len(chunks)
    return [_line(code, batch, i + 1, total, ch)
            for i, ch in enumerate(chunks)]


# 锁定日线解析常量与 HOT_TYPES 五元组，防止与云端契约和既有四类型回归漂移。
class DailyBarsParseTest(unittest.TestCase):
    def test_constants_and_hot_types(self):
        self.assertEqual(
            up.HOT_TYPES,
            ("holdings_watch", "carrier_shadow", "sell_obs_snapshot",
             "minute_bars", "daily_bars"))
        self.assertIn(up.DAILY_BARS_TYPE, up.HOT_TYPES)
        self.assertEqual(up.DAILY_BARS_TYPE, "daily_bars")
        self.assertEqual(up.DAILY_BARS_MARK, "DAILY_BARS ")
        self.assertEqual(up.DAILY_BARS_CURSOR_NAME, "daily_bars_log_state.json")
        self.assertEqual(up.DAILY_BARS_OUTBOX_NAME, "daily_bars_outbox.json")
        self.assertEqual(up.DAILY_BARS_MAX_EVENT_BYTES, 48 * 1024)
        self.assertEqual(up.DAILY_BARS_MAX_EVENTS_PER_RUN, 8)
        self.assertEqual(up.DAILY_BARS_MAX_ROWS_PER_EVENT, 256)
        self.assertEqual(up.DAILY_BARS_OUTBOX_MAX, 64)
        self.assertEqual(up.DAILY_BARS_MAX_DAYS_PER_LINE, 16)
        self.assertEqual(up.DAILY_BARS_DUP_REPAIR_LEN, 14)

    def test_parse_roundtrip_and_malformed(self):
        rows = _rows(16)
        line = _line("000521.SZ", "20261222-3", 2, 5, rows)
        doc = up._parse_daily_bars_line("[local_strategy] " + line)
        self.assertEqual(doc["code"], "000521.SZ")
        self.assertEqual(doc["batch"], "20261222-3")
        self.assertEqual(doc["seq"], 2)
        self.assertEqual(doc["total"], 5)
        self.assertEqual(len(doc["rows"]), 16)
        self.assertEqual(doc["rows"][0]["day"], rows[0][0])
        self.assertAlmostEqual(doc["rows"][0]["close"], rows[0][4])
        self.assertAlmostEqual(doc["rows"][0]["volume"], rows[0][5])
        # Empty / missing marker / wrong shape tokens.
        # 空行/缺标记/字段残缺一律返回 None，保证坏日志行不阻断同轮其他事件。
        self.assertIsNone(up._parse_daily_bars_line("hello world"))
        base = dict(code="000521.SZ", batch="20261222-1", seq=1, total=1,
                    rows=[_row()])
        self.assertIsNotNone(up._parse_daily_bars_line(
            _line("000521.SZ", "20261222-1", 1, 1, [_row()])))
        for kw in (
                dict(src="hithink"), dict(basis="back"), dict(vol_unit="lot"),
                dict(version="2"), dict(code="BAD"), dict(code="000521.HK"),
                dict(batch="20261222"), dict(batch="20261222-0"),
                dict(batch="20260230-1"), dict(seq=0, total=1),
                dict(seq=2, total=1), dict(seq=1, total=257)):
            self.assertIsNone(up._parse_daily_bars_line(_line(
                kw.get("code", "000521.SZ"), kw.get("batch", "20261222-1"),
                kw.get("seq", 1), kw.get("total", 1), [_row()],
                src=kw.get("src", "qmt"), basis=kw.get("basis", "front"),
                vol_unit=kw.get("vol_unit", "share"),
                version=kw.get("version", "1"))), kw)
        # 17 rows on one line rejected; duplicate day rejected.
        self.assertIsNone(up._parse_daily_bars_line(
            _line("000521.SZ", "20261222-1", 1, 1, _rows(17))))
        dup = [_row(DAY), _row(DAY, 11.0)]
        self.assertIsNone(up._parse_daily_bars_line(
            _line("000521.SZ", "20261222-1", 1, 1, dup)))
        # Bad numeric / non-positive / range / negative / duplicate token.
        # 非法数值、非正价、高低区间倒挂与重复日逐行拒收，不产出半截事件。
        bad_rows = [
            (DAY, 10.0, 10.5, 9.5, 10.2, 1000.0),
            (DAY, "nan", 10.5, 9.5, 10.2, 1000.0, 1000.0),
            (DAY, 0.0, 10.5, 9.5, 10.2, 1000.0, 1000.0),
            (DAY, 10.0, 10.05, 9.5, 10.5, 1000.0, 1000.0),
            (DAY, 10.0, 10.5, 9.5, 10.2, -1.0, 1000.0),
            (DAY, 10.0, 10.5, 9.5, 10.2, 1000.0, -1.0),
        ]
        for r in bad_rows:
            data = ",".join(str(x) for x in r)
            raw = ("DAILY_BARS v=1 src=qmt code=000521.SZ basis=front "
                   "vol_unit=share batch=20261222-1 seq=1/1 data=" + data)
            self.assertIsNone(up._parse_daily_bars_line(raw), r)
        dup_tok = _line("000521.SZ", "20261222-1", 1, 1, [_row()]) + " src=qmt"
        self.assertIsNone(up._parse_daily_bars_line(dup_tok))
        self.assertIsNone(up._parse_daily_bars_line(
            _line("000521.SZ", "20261222-1", 1, 1, [_row()]).split(" data=")[0]))
        self.assertIsNone(up._parse_daily_bars_line(
            _line("000521.SZ", "20261222-1", 1, 1, [_row()]) + " junk"))
        # QMT logger 14-byte tandem duplicate repair (header/data); strict
        # validation still applies after repair.
        # 中文：QMT 日志 14 字节重复片段修复（表头/数据），修复后仍走严格校验。
        good_line = _line("000521.SZ", "20261222-1", 1, 1, [_row()])
        bad_header = good_line.replace(
            "code=", "c v=1 src=qmt code=", 1)
        self.assertEqual(
            up._parse_daily_bars_line("[local_strategy] " + bad_header)["code"],
            "000521.SZ")
        good_data = _data([_row()])
        bad_data = good_data[:14] + good_data[:14] + good_data[14:]
        raw_data = ("DAILY_BARS v=1 src=qmt code=000521.SZ basis=front "
                    "vol_unit=share batch=20261222-1 seq=1/1 data=" + bad_data)
        doc = up._parse_daily_bars_line("[local_strategy] " + raw_data)
        self.assertEqual(len(doc["rows"]), 1)
        self.assertAlmostEqual(doc["rows"][0]["close"], _row()[4])
        bad_code = good_line.replace("000521.SZ", "BAD", 1).replace(
            "code=", "c v=1 src=qmt code=", 1)
        self.assertIsNone(up._parse_daily_bars_line(bad_code))

    # 锁定事件形状、qmt/hithink 来源白名单与 rows_count 上限，禁止备注伪造来源。
    def test_event_shape_source_and_validation(self):
        rows = [{"code": "000521.SZ", "day": DAY, "open": 10.0, "high": 10.5,
                 "low": 9.5, "close": 10.2, "volume": 1000.0,
                 "amount": 10250.0}]
        ev = up._daily_bars_event_for_rows("u_test", "vtest", rows)
        self.assertEqual(set(ev.keys()),
                         {"type", "user_id", "source", "basis",
                          "volume_unit", "strategy_version", "rows"})
        self.assertEqual(ev["type"], "daily_bars")
        self.assertEqual(ev["source"], "qmt")
        self.assertEqual(ev["basis"], "front")
        self.assertEqual(ev["volume_unit"], "share")
        self.assertEqual(ev["strategy_version"], "vtest")
        self.assertEqual(set(ev["rows"][0].keys()),
                         {"code", "day", "basis", "volume_unit", "open",
                          "high", "low", "close", "volume", "amount"})
        ev2 = up._daily_bars_event_for_rows("u_test", "", rows, source="hithink")
        self.assertEqual(ev2["source"], "hithink")
        self.assertIsNone(up._daily_bars_event_for_rows(
            "u", "v", rows, source="other"))
        self.assertIsNone(up._daily_bars_event_for_rows("u", "v", []))
        self.assertIsNone(up._daily_bars_event_for_rows(
            "u", "v", [dict(rows[0], code="BAD")]))
        self.assertIsNone(up._daily_bars_event_for_rows(
            "u", "v", [dict(rows[0], day="20260230")]))
        self.assertIsNone(up._daily_bars_event_for_rows(
            "u", "v", [dict(rows[0], close=float("nan"))]))
        self.assertIsNone(up._daily_bars_event_for_rows(
            "u", "v", [dict(rows[0], close=0)]))
        self.assertIsNone(up._daily_bars_event_for_rows(
            "u", "v", [dict(rows[0], high=10.0, close=10.5)]))
        self.assertIsNone(up._daily_bars_event_for_rows(
            "u", "v", [dict(rows[0], volume=-1)]))
        self.assertIsNone(up._daily_bars_event_for_rows(
            "u", "v", [dict(rows[0], volume=True)]))
        self.assertIsNone(up._daily_bars_event_for_rows(
            "u", "v", [dict(rows[0], open=None)]))
        self.assertIsNone(up._daily_bars_event_for_rows(
            "u", "v", [dict(rows[0]) for _ in range(257)]))
        code_upper = up._daily_bars_event_for_rows(
            "u", "v", [dict(rows[0], code="000521.sz")])
        self.assertEqual(code_upper["rows"][0]["code"], "000521.SZ")


# 构造独立临时目录与状态文件路径，验证游标与 outbox 不和分钟线状态互相覆盖。
class DailyBarsUplinkTest(unittest.TestCase):
    def setUp(self):
        # 先例 test_claim_release：同进程收集时其它模块 import 期 logging.disable(CRITICAL)，
        # 会遮蔽 assertLogs；每条用例独立复位并在清理时还原。
        prev_disable = logging.Logger.manager.disable
        logging.disable(logging.NOTSET)
        self.addCleanup(logging.disable, prev_disable)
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
        self.cursor_path = os.path.join(self.root, up.DAILY_BARS_CURSOR_NAME)
        self.outbox_path = os.path.join(self.root, up.DAILY_BARS_OUTBOX_NAME)
        self.uplink_state_path = os.path.join(self.root, "uplink_state.json")

    def _client(self, opener=None, now=1797900000.0):
        return up.ReportUplink(self.cfg, now_fn=lambda: now,
                               opener=opener or _RecordOpener())

    def _write(self, text, mode="w"):
        with open(self.log, mode, encoding="utf-8") as fh:
            fh.write(text)

    def _prefixed(self, lines):
        return "".join("[local_strategy] " + ln + "\n" for ln in lines)

    # 锁定事件生成、游标推进与 outbox/状态文件相互独立，2xx 前不写已发哈希。
    def test_build_event_shape_cursor_and_independent_files(self):
        lines = _line_groups("000521.SZ", "20261222-1", _rows(17))
        self._write("noise\n" + self._prefixed(lines))
        opener = _RecordOpener()
        client = self._client(opener)
        events = client.build_events(types=["daily_bars"])
        self.assertEqual(len(events), 1)
        ev = events[0]
        self.assertEqual(ev["type"], "daily_bars")
        self.assertEqual(ev["source"], "qmt")
        self.assertEqual(ev["user_id"], "u_test")
        self.assertEqual(ev["strategy_version"], "vtest")
        self.assertEqual(len(ev["rows"]), 17)
        self.assertEqual(ev["rows"][0]["day"], _rows(17)[0][0])
        self.assertEqual(ev["rows"][-1]["day"], _rows(17)[-1][0])
        self.assertFalse(os.path.exists(self.cursor_path))
        self.assertFalse(os.path.exists(self.outbox_path))
        report = client.run_once(types=["daily_bars"])
        self.assertEqual(report["sent"], 1)
        self.assertEqual(len(opener.bodies), 1)
        self.assertTrue(os.path.exists(self.cursor_path))
        cursor = json.load(open(self.cursor_path, encoding="utf-8"))
        self.assertEqual(set(cursor.keys()),
                         {"log_path", "log_mtime_ns", "offset", "updated_at"})
        self.assertEqual(cursor["log_path"], self.log)
        self.assertEqual(cursor["offset"], os.path.getsize(self.log))
        self.assertNotIn("token", json.dumps(cursor))
        if os.name != "nt":
            self.assertEqual(os.stat(self.cursor_path).st_mode & 0o777, 0o600)
        state = json.load(open(self.uplink_state_path, encoding="utf-8"))
        self.assertEqual(set(state.keys()),
                         {"sent_hashes", "dead_hashes", "skips", "stats",
                          "saved_at", "quarantined"})
        for key in state:
            self.assertNotIn("daily", key)
        # Second run: nothing new, cursor unchanged.
        opener2 = _RecordOpener()
        report2 = self._client(opener2).run_once(types=["daily_bars"])
        self.assertEqual(report2["sent"], 0)
        self.assertEqual(opener2.bodies, [])

    def test_incremental_cursor_and_no_marker_advance(self):
        self._write("hello\nworld\n")
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["daily_bars"])
        self.assertEqual(report["sent"], 0)
        cursor = json.load(open(self.cursor_path, encoding="utf-8"))
        self.assertEqual(cursor["offset"], os.path.getsize(self.log))
        # Append first line, then a second line after a successful run.
        line1 = _line("000521.SZ", "20261222-1", 1, 1, [_row()])
        self._write("[local_strategy] " + line1 + "\n", "a")
        opener2 = _RecordOpener()
        report2 = self._client(opener2).run_once(types=["daily_bars"])
        self.assertEqual(report2["sent"], 1)
        line2 = _line("600000.SH", "20261222-2", 1, 1, [_row(DAY, 20.0)])
        self._write("[local_strategy] " + line2 + "\n", "a")
        opener3 = _RecordOpener()
        report3 = self._client(opener3).run_once(types=["daily_bars"])
        self.assertEqual(report3["sent"], 1)
        self.assertEqual(opener3.bodies[0]["rows"][0]["code"], "600000.SH")
        self.assertEqual(
            json.load(open(self.cursor_path, encoding="utf-8"))["offset"],
            os.path.getsize(self.log))

    def test_incomplete_line_waits_for_newline(self):
        line = "[local_strategy] " + _line(
            "000521.SZ", "20261222-1", 1, 1, [_row()]) + "\n"
        self._write("prefix\n" + line[:-1])
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["daily_bars"])
        self.assertEqual(report["sent"], 0)
        # Complete prefix ("prefix\n") advances; the unterminated line waits.
        cursor = json.load(open(self.cursor_path, encoding="utf-8"))
        self.assertEqual(cursor["offset"], len("prefix\n"))
        self._write("\n", "a")
        opener2 = _RecordOpener()
        report2 = self._client(opener2).run_once(types=["daily_bars"])
        self.assertEqual(report2["sent"], 1)
        self.assertEqual(len(opener2.bodies), 1)

    def test_missing_shard_waits_and_complete_prefix_cursor(self):
        first = _line("000521.SZ", "20261222-1", 1, 1, [_row()])
        rows2 = _rows(2)
        shard1 = _line("600000.SH", "20261222-2", 1, 2, rows2[:1])
        shard2 = _line("600000.SH", "20261222-2", 2, 2, rows2[1:])
        self._write("[local_strategy] " + first + "\n"
                    "[local_strategy] " + shard1 + "\n")
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["daily_bars"])
        self.assertEqual(report["sent"], 1)
        self.assertEqual(len(opener.bodies), 1)
        cursor = json.load(open(self.cursor_path, encoding="utf-8"))
        # Only the complete first line advances the cursor.
        self.assertEqual(cursor["offset"],
                         len("[local_strategy] " + first + "\n"))
        # Append missing shard 2; new process resumes and sends the group.
        self._write("[local_strategy] " + shard2 + "\n", "a")
        opener2 = _RecordOpener()
        report2 = self._client(opener2).run_once(types=["daily_bars"])
        self.assertEqual(report2["sent"], 1)
        self.assertEqual(len(opener2.bodies[0]["rows"]), 2)
        self.assertEqual(opener2.bodies[0]["rows"][0]["code"], "600000.SH")

    def test_incomplete_batch_before_trailing_lines_is_dropped(self):
        """缺片组后已有后续日志行 => 丢弃该组并推进游标，后续完整批次照常上行。"""
        rows2 = _rows(2)
        shard1 = _line("600000.SH", "20261222-2", 1, 2, rows2[:1])
        good = _line("000521.SZ", "20261222-3", 1, 1, [_row()])
        self._write("[local_strategy] " + shard1 + "\n"
                    "[local_strategy] " + good + "\nnext\n")
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["daily_bars"])
        self.assertEqual(report["sent"], 1)
        self.assertEqual(len(opener.bodies), 1)
        self.assertEqual(opener.bodies[0]["rows"][0]["code"], "000521.SZ")
        self.assertEqual(
            json.load(open(self.cursor_path, encoding="utf-8"))["offset"],
            os.path.getsize(self.log))

    # 中文：日志行 14 字节重片段修复后仍可严格解析并随批上传。
    def test_tandem_duplicate_log_line_repaired_and_uploaded(self):
        good_header = _line("000521.SZ", "20261222-1", 1, 1, [_row()]).replace(
            "code=", "c v=1 src=qmt code=", 1)
        good_data = _data([_row(DAY, 11.0)])
        bad_data = good_data[:14] + good_data[:14] + good_data[14:]
        corrupt_data = ("DAILY_BARS v=1 src=qmt code=600000.SH basis=front "
                        "vol_unit=share batch=20261222-2 seq=1/1 data=" + bad_data)
        self._write("[local_strategy] " + good_header + "\n"
                    "[local_strategy] " + corrupt_data + "\n")
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["daily_bars"])
        self.assertEqual(report["sent"], 1)
        self.assertEqual(len(opener.bodies), 1)
        self.assertEqual([r["code"] for r in opener.bodies[0]["rows"]],
                         ["000521.SZ", "600000.SH"])
        self.assertAlmostEqual(opener.bodies[0]["rows"][1]["close"],
                               _row(DAY, 11.0)[4])
        self.assertEqual(
            json.load(open(self.cursor_path, encoding="utf-8"))["offset"],
            os.path.getsize(self.log))

    # 中文：尾部未齐分片先等待，出现新行后丢弃并推进游标。
    def test_trailing_incomplete_batch_waits_then_drops_after_new_line(self):
        rows2 = _rows(2)
        shard1 = _line("600000.SH", "20261222-2", 1, 2, rows2[:1])
        self._write("[local_strategy] " + shard1 + "\n")
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["daily_bars"])
        self.assertEqual(report["sent"], 0)
        self.assertFalse(os.path.exists(self.cursor_path))
        self._write("trailing\n", "a")
        opener2 = _RecordOpener()
        report2 = self._client(opener2).run_once(types=["daily_bars"])
        self.assertEqual(report2["sent"], 0)
        self.assertEqual(opener2.bodies, [])
        self.assertEqual(
            json.load(open(self.cursor_path, encoding="utf-8"))["offset"],
            os.path.getsize(self.log))

    # 锁定 256 行与 48KB 双阈值切分，确保单事件严格小于云端上限。
    def test_256_row_and_48kb_split(self):
        rows = _rows(300)
        lines = _line_groups("000521.SZ", "20261222-1", rows)
        self._write(self._prefixed(lines))
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["daily_bars"])
        self.assertGreaterEqual(report["sent"], 2)
        total_rows = 0
        for body in opener.bodies:
            raw = json.dumps(body, ensure_ascii=True,
                             separators=(",", ":")).encode("utf-8")
            self.assertLessEqual(len(raw), up.DAILY_BARS_MAX_EVENT_BYTES)
            self.assertLessEqual(len(body["rows"]),
                                 up.DAILY_BARS_MAX_ROWS_PER_EVENT)
            total_rows += len(body["rows"])
        self.assertEqual(total_rows, 300)
        # Outbox carries remaining events across runs when cap is reached.
        self.assertEqual(
            json.load(open(self.cursor_path, encoding="utf-8"))["offset"],
            os.path.getsize(self.log))

    # 锁定单轮事件上限与下一轮续跑收敛：游标不丢行，最终全部读完。
    def test_per_run_cap_and_next_run_converges(self):
        lines = []
        two = _rows(2, start=datetime.date(2024, 1, 1))
        for i in range(10):
            code = "%06d.SZ" % (i + 1)
            lines.append(_line(code, "20261222-%d" % (i + 1), 1, 1,
                               two))
        self._write(self._prefixed(lines))
        old_cap = up.DAILY_BARS_MAX_EVENTS_PER_RUN
        old_rows = up.DAILY_BARS_MAX_ROWS_PER_EVENT
        up.DAILY_BARS_MAX_EVENTS_PER_RUN = 8
        up.DAILY_BARS_MAX_ROWS_PER_EVENT = 2
        try:
            opener1 = _RecordOpener()
            report1 = self._client(opener1).run_once(types=["daily_bars"])
            self.assertEqual(report1["sent"], 8)
            opener2 = _RecordOpener()
            report2 = self._client(opener2).run_once(types=["daily_bars"])
            self.assertEqual(report2["sent"], 2)
            codes = set()
            for body in opener1.bodies + opener2.bodies:
                for row in body["rows"]:
                    codes.add(row["code"])
            self.assertEqual(len(codes), 10)
            self.assertEqual(
                json.load(open(self.cursor_path, encoding="utf-8"))["offset"],
                os.path.getsize(self.log))
        finally:
            up.DAILY_BARS_MAX_EVENTS_PER_RUN = old_cap
            up.DAILY_BARS_MAX_ROWS_PER_EVENT = old_rows

    # 发送失败时游标保持原位且 outbox 落盘，重试不重复也不漏行。
    def test_retry_keeps_cursor_and_outbox_persists(self):
        self._write("[local_strategy] " + _line(
            "000521.SZ", "20261222-1", 1, 1, [_row(DAY), _row(DAY, 11.0)
                                              ][:1]) + "\n")
        opener1 = _RecordOpener(statuses=[503])
        client = self._client(opener1)
        report = client.run_once(types=["daily_bars"])
        self.assertEqual(report["retry"], 1)
        self.assertEqual(report["sent"], 0)
        self.assertFalse(os.path.exists(self.cursor_path))
        self.assertTrue(os.path.exists(self.outbox_path))
        outbox = json.load(open(self.outbox_path, encoding="utf-8"))
        self.assertEqual(len(outbox["events"]), 1)
        self.assertEqual(len(opener1.bodies), 1)
        opener2 = _RecordOpener()
        report2 = self._client(opener2).run_once(types=["daily_bars"])
        self.assertEqual(report2["sent"], 1)
        self.assertEqual(len(opener2.bodies), 1)
        self.assertEqual(
            json.load(open(self.cursor_path, encoding="utf-8"))["offset"],
            os.path.getsize(self.log))
        self.assertEqual(
            json.load(open(self.outbox_path, encoding="utf-8"))["events"], [])
        opener3 = _RecordOpener()
        report3 = self._client(opener3).run_once(types=["daily_bars"])
        self.assertEqual(report3["sent"], 0)
        self.assertEqual(opener3.bodies, [])

    def test_sent_hash_dedupe_and_malformed_log_line_ignored(self):
        good = "[local_strategy] " + _line(
            "000521.SZ", "20261222-1", 1, 1, [_row()]) + "\n"
        bad = "DAILY_BARS v=1 src=qmt code=BAD basis=front vol_unit=share " \
              "batch=20261222-1 seq=1/1 data=20261222,10,10.5,9.5,10.2,1,1\n"
        self._write(bad + good)
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["daily_bars"])
        self.assertEqual(report["sent"], 1)
        self.assertEqual(
            json.load(open(self.cursor_path, encoding="utf-8"))["offset"],
            os.path.getsize(self.log))
        # Losing the cursor file must not resend: sent hash suppresses it.
        os.remove(self.cursor_path)
        opener2 = _RecordOpener()
        report2 = self._client(opener2).run_once(types=["daily_bars"])
        self.assertEqual(report2["sent"], 0)
        self.assertEqual(opener2.bodies, [])
        self.assertTrue(os.path.exists(self.cursor_path))

    # 锁定 outbox 溢出只丢最旧事件并计数，保护有界内存与最新读数。
    def test_outbox_overflow_drops_oldest(self):
        old_max = up.DAILY_BARS_OUTBOX_MAX
        up.DAILY_BARS_OUTBOX_MAX = 2
        try:
            client = self._client()
            logger = logging.getLogger(up.LOG.name)
            with self.assertLogs(logger, level="WARNING") as cm:
                for i in range(3):
                    ev = up._daily_bars_event_for_rows(
                        "u_test", "vtest",
                        [{"code": "%06d.SZ" % (i + 1), "day": DAY,
                          "open": 10.0, "high": 10.5, "low": 9.5,
                          "close": 10.2, "volume": 100.0,
                          "amount": 1000.0}])
                    client._daily_bars_append_outbox(ev, [])
            self.assertEqual(len(client._daily_bars_outbox), 2)
            self.assertEqual(client.stats.get("daily_outbox_drop"), 1)
            self.assertTrue(any("DAILY_OUTBOX_DROP" in line for line in cm.output))
            codes = [e["event"]["rows"][0]["code"]
                     for e in client._daily_bars_outbox]
            self.assertEqual(codes, ["000002.SZ", "000003.SZ"])
        finally:
            up.DAILY_BARS_OUTBOX_MAX = old_max

    # 锁定 hithink 备份事件并入同一 outbox，单点异常隔离不影响 QMT 事件上行。
    def test_backup_events_append_outbox_and_isolate_errors(self):
        params_path = os.path.join(self.root, "params.json")
        with open(self.cfg, "w", encoding="utf-8") as fh:
            json.dump({"token": "fake", "user_id": "u_test",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_strategy_file": self.strategy,
                       "uplink_state_dir": self.root,
                       "uplink_params_file": params_path}, fh)
        need = {"day": DAY, "basis": "front", "volume_unit": "share",
                "items": [{"code": "000521.SZ", "days": ["20261219"]}]}
        with open(params_path, "w", encoding="utf-8") as fh:
            json.dump({"params": {"daily_bars_upload_enabled": True,
                                  "daily_bars_need": need}}, fh)
        self._write("noise\n")
        fake_rows = [{"code": "000521.SZ", "day": "20261219",
                      "open": 10.0, "high": 10.5, "low": 9.5,
                      "close": 10.2, "volume": 500.0, "amount": 5100.0}]
        orig_collect = box_daily_backup.collect
        calls = []

        def fake_collect(need_arg, qmt_summary=None, state_dir=None,
                         now_fn=None, **kw):
            calls.append((need_arg, qmt_summary, state_dir))
            return [dict(r) for r in fake_rows]

        # 注入伪 box_daily_backup 模块验证延迟导入与异常隔离路径。
        # D9: hithink backup is default-off; this behavioral path uses env rollback.
        # 夹具注入受控 collect，验证上行分片重组与来源标记。
        box_daily_backup.collect = fake_collect
        saved_qmt = sys.modules.get("qmt_gateway.box_daily_backup")
        sys.modules["qmt_gateway.box_daily_backup"] = box_daily_backup
        old_env = os.environ.get("DAILY_BARS_HITHINK_BACKUP")
        os.environ["DAILY_BARS_HITHINK_BACKUP"] = "1"
        try:
            client = self._client()
            events = client._build_daily_bars_backup_events()
            self.assertEqual(len(events), 1)
            self.assertEqual(events[0]["source"], "hithink")
            self.assertEqual(events[0]["rows"][0]["basis"], "front")
            self.assertEqual(events[0]["rows"][0]["volume_unit"], "share")
            self.assertEqual(len(calls), 1)
            self.assertEqual(calls[0][0], need)
            self.assertEqual(calls[0][2], self.root)
            self.assertEqual(len(client._daily_bars_outbox), 1)
            self.assertFalse(os.path.exists(self.cursor_path))
            # Backup event does not touch QMT line candidates.
            self.assertEqual(client._daily_bars_candidates, [])
            # Outbox event drains on run_once.
            opener = _RecordOpener()
            report = self._client(opener).run_once(types=["daily_bars"])
            self.assertEqual(report["sent"], 1)
            self.assertEqual(opener.bodies[0]["source"], "hithink")
            # Exception inside backup never blocks QMT daily events.
            def boom(*a, **k):
                raise RuntimeError("boom")
            box_daily_backup.collect = boom
            client2 = self._client()
            self.assertEqual(client2._build_daily_bars_backup_events(), [])
            self._write("[local_strategy] " + _line(
                "000521.SZ", "20261222-1", 1, 1, [_row()]) + "\n", "a")
            opener2 = _RecordOpener()
            report2 = self._client(opener2).run_once(types=["daily_bars"])
            self.assertEqual(report2["sent"], 1)
            self.assertEqual(opener2.bodies[0]["source"], "qmt")
            # 开关关闭或缺口清单非法时不得产生任何备份事件。
            box_daily_backup.collect = fake_collect
            with open(params_path, "w", encoding="utf-8") as fh:
                json.dump({"params": {"daily_bars_upload_enabled": False,
                                      "daily_bars_need": need}}, fh)
            os.utime(params_path, (1, 1))
            self.assertEqual(self._client()._build_daily_bars_backup_events(), [])
        finally:
            box_daily_backup.collect = orig_collect
            if old_env is None:
                os.environ.pop("DAILY_BARS_HITHINK_BACKUP", None)
            else:
                os.environ["DAILY_BARS_HITHINK_BACKUP"] = old_env
            if saved_qmt is None:
                sys.modules.pop("qmt_gateway.box_daily_backup", None)
            else:
                sys.modules["qmt_gateway.box_daily_backup"] = saved_qmt

    # D9: build_events 默认不调 hithink 备份；仅 env DAILY_BARS_HITHINK_BACKUP 显式开启才追加。
    def test_backup_events_default_off_and_env_rollback(self):
        params_path = os.path.join(self.root, "params.json")
        with open(self.cfg, "w", encoding="utf-8") as fh:
            json.dump({"token": "fake", "user_id": "u_test",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_strategy_file": self.strategy,
                       "uplink_state_dir": self.root,
                       "uplink_params_file": params_path}, fh)
        need = {"day": DAY, "basis": "front", "volume_unit": "share",
                "items": [{"code": "000521.SZ", "days": ["20261219"]}]}
        with open(params_path, "w", encoding="utf-8") as fh:
            json.dump({"params": {"daily_bars_upload_enabled": True,
                                  "daily_bars_need": need}}, fh)
        fake_rows = [{"code": "000521.SZ", "day": "20261219",
                      "open": 10.0, "high": 10.5, "low": 9.5,
                      "close": 10.2, "volume": 500.0, "amount": 5100.0}]
        orig_collect = box_daily_backup.collect
        old_env = os.environ.get("DAILY_BARS_HITHINK_BACKUP")
        os.environ.pop("DAILY_BARS_HITHINK_BACKUP", None)
        calls = []

        def fake_collect(need_arg, qmt_summary=None, state_dir=None,
                         now_fn=None, **kw):
            calls.append(need_arg)
            return [dict(r) for r in fake_rows]

        # 默认关闭 hithink 备份；仅显式开关开启才允许 collect 注入。
        box_daily_backup.collect = fake_collect
        saved_qmt = sys.modules.get("qmt_gateway.box_daily_backup")
        sys.modules["qmt_gateway.box_daily_backup"] = box_daily_backup
        try:
            events = self._client().build_events(types=["daily_bars"])
            self.assertEqual([e for e in events if e.get("source") == "hithink"], [])
            self.assertEqual(calls, [])
            os.environ["DAILY_BARS_HITHINK_BACKUP"] = "1"
            events2 = self._client().build_events(types=["daily_bars"])
            self.assertEqual(len([e for e in events2 if e.get("source") == "hithink"]), 1)
            self.assertEqual(len(calls), 1)
        finally:
            box_daily_backup.collect = orig_collect
            if old_env is None:
                os.environ.pop("DAILY_BARS_HITHINK_BACKUP", None)
            else:
                os.environ["DAILY_BARS_HITHINK_BACKUP"] = old_env
            if saved_qmt is None:
                sys.modules.pop("qmt_gateway.box_daily_backup", None)
            else:
                sys.modules["qmt_gateway.box_daily_backup"] = saved_qmt

    def test_types_default_and_explicit_exclusion(self):
        self._write(self._prefixed(
            [_line("000521.SZ", "20261222-1", 1, 1, [_row()])]))
        opener = _RecordOpener()
        report = self._client(opener).run_once(types=["sell_obs_snapshot"])
        self.assertEqual(report["sent"], 0)
        self.assertEqual(opener.bodies, [])
        self.assertFalse(os.path.exists(self.cursor_path))
        self.assertFalse(os.path.exists(self.outbox_path))
        # T8 default (types=None) includes daily_bars.
        self.assertIn(up.DAILY_BARS_TYPE, up.HOT_TYPES)
        opener2 = _RecordOpener()
        report2 = self._client(opener2).run_once()
        types_sent = [b.get("type") for b in opener2.bodies]
        self.assertIn("daily_bars", types_sent)
        # Explicit T10 list omitting daily_bars excludes it.
        self._write("[local_strategy] " + _line(
            "600000.SH", "20261222-2", 1, 1, [_row(DAY, 20.0)]) + "\n")
        opener3 = _RecordOpener()
        events = self._client(opener3).build_events(
            types=["holdings_watch", "carrier_shadow"])
        self.assertEqual([e for e in events if e.get("type") == "daily_bars"], [])


if __name__ == "__main__":
    unittest.main()
