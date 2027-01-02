# -*- coding: utf-8 -*-
"""§PROTECTIVE-WATERLINE（2026-12-29）云端诊断上报行为腿。

覆盖：
  1. report_uplink 常量与 cursor-only 约束（无 outbox、独立游标、不改 uplink_state.json）；
  2. PROTECTIVE_COST/WATERLINE/FRESH_CHECK 行解析、畸形/超长/非 ASCII 行丢弃不崩、
     32 行封顶与 more/dropped/counts、两级 at 口径与行键集；
  3. 增量扫描、截断重定位、无完整行/读失败不推进、retry 不推进 cursor、
     sent/dead/seen/无目标事件时推进 cursor、同内容 seen 去重；
  4. build_events 默认包含/T10 显式过滤、FORCE_REPOST_TYPES/HOT_TYPES 不含它；
  5. golden 契约键集与信封子集。
"""
import json
import os
import shutil
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
sys.path.insert(0, GW_DIR)

import report_uplink as up  # noqa: E402

GOLDEN_PATH = os.path.join(REPO, "qmt_gateway", "contract", "report_fields.json")
BJ = timezone(timedelta(hours=8))
DAY = "20261229"
AT_TS = int(datetime(2026, 12, 29, 14, 31, 5, tzinfo=BJ).timestamp())
FIXED = float(AT_TS)
AT_ISO = datetime.fromtimestamp(AT_TS, BJ).isoformat()
SECRET = "FAKE-SECRET-TOKEN-PROTECTIVE-DIAG"

COST_LINE = ("PROTECTIVE_COST v=1 day=%s at=09:41:18 sym=600721.SH "
             "src=tp_plan raw=9.8284 cost=9.17 qty=1100" % DAY)
WL_LINE = ("PROTECTIVE_WATERLINE v=1 day=%s at=09:41:18 sym=600721.SH "
           "act=veto reason=above_water cost=9.17 line=8.39 last=8.55" % DAY)
FRESH_OK = ("PROTECTIVE_FRESH_CHECK v=1 day=%s at=09:41:18 sym=600721.SH "
            "leg=stop_loss snap=8.47 fresh=8.54 cost=9.17 line=8.39 "
            "result=ok reason=-" % DAY)
FRESH_VETO = ("PROTECTIVE_FRESH_CHECK v=1 day=%s at=09:41:18 sym=600721.SH "
              "leg=stop_loss snap=8.47 fresh=8.54 cost=9.17 line=8.39 "
              "result=veto reason=protective_fresh_veto_recovered" % DAY)
RULE_LINE = ("RULE_SHADOW_HITS v=1 day=%s at=%d n=1 codes=600519 "
             "k=0 more=0" % (DAY, AT_TS))

EVENT_KEYS = {"type", "user_id", "version", "day", "at", "counts",
              "protective_rows", "more", "dropped"}
ROW_KEYS = {"k", "sym", "leg", "src", "cost", "line", "last", "fresh",
            "result", "reason", "at"}


def _write_bytes(path, content):
    if isinstance(content, bytes):
        with open(path, "wb") as fh:
            fh.write(content)
    else:
        with open(path, "w", encoding="utf-8") as fh:
            fh.write(content)


class ProtectiveDiagConstantsTest(unittest.TestCase):
    # 中文：常量值、无 outbox 常量/文件、不被 FORCE/HOT 收录、UPLINK_VERSION 不变。
    def test_constants_and_no_outbox(self):
        self.assertEqual(up.PROTECTIVE_DIAG_TYPE, "protective_diag")
        self.assertEqual(up.PROTECTIVE_DIAG_MARKERS, (
            "PROTECTIVE_COST v=1 ", "PROTECTIVE_WATERLINE v=1 ",
            "PROTECTIVE_FRESH_CHECK v=1 "))
        self.assertEqual(up.PROTECTIVE_DIAG_TAIL_WINDOW, 256 * 1024)
        self.assertEqual(up.PROTECTIVE_DIAG_CURSOR_NAME,
                         "protective_diag_log_state.json")
        self.assertEqual(up.PROTECTIVE_DIAG_MAX_ROWS, 32)
        self.assertEqual(up.PROTECTIVE_DIAG_MAX_BYTES, 8192)
        self.assertFalse(hasattr(up, "PROTECTIVE_DIAG_OUTBOX"))
        self.assertFalse(hasattr(up, "PROTECTIVE_DIAG_OUTBOX_NAME"))
        self.assertNotIn(up.PROTECTIVE_DIAG_TYPE, up.FORCE_REPOST_TYPES)
        self.assertNotIn(up.PROTECTIVE_DIAG_TYPE, up.HOT_TYPES)
        self.assertEqual(up.UPLINK_VERSION, "uplink-v03-20261223")
        self.assertEqual(up.FORCE_REPOST_TYPES, ("positions", "account", "order"))
        self.assertEqual(up.HOT_TYPES, (
            "holdings_watch", "carrier_shadow", "sell_obs_snapshot",
            "minute_bars", "daily_bars"))
        # 中文：源码里也不得有 PROTECTIVE_DIAG_OUTBOX 之类的常量残留。
        with open(os.path.join(GW_DIR, "report_uplink.py"), encoding="utf-8") as fh:
            source = fh.read()
        self.assertNotIn("PROTECTIVE_DIAG_OUTBOX", source)


class ProtectiveDiagUplinkTest(unittest.TestCase):
    """中文：report_uplink 扫描策略日志、构造事件与 cursor 提交语义的行为测试。"""

    def _make_client(self, log_text, opener):
        root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, root, ignore_errors=True)
        qmt = os.path.join(root, "QMT")
        log_dir = os.path.join(qmt, "userdata", "log")
        os.makedirs(log_dir)
        strategy = os.path.join(qmt, "python", "installed.py")
        os.makedirs(os.path.dirname(strategy))
        _write_bytes(strategy, 'STRATEGY_VERSION = "vtest"\n')
        log = os.path.join(log_dir, "XtClient_FormulaOutput_20261229.log")
        _write_bytes(log, log_text)
        cfg = os.path.join(root, "config.xt.json")
        with open(cfg, "w", encoding="utf-8") as fh:
            json.dump({"token": SECRET, "user_id": "u_pd01",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_strategy_file": strategy,
                       "uplink_state_dir": root}, fh)
        client = up.ReportUplink(cfg, now_fn=lambda: FIXED, opener=opener)
        cursor = os.path.join(root, up.PROTECTIVE_DIAG_CURSOR_NAME)
        return root, log, client, cursor

    def _append(self, log, text):
        with open(log, "ab") as fh:
            fh.write(text.encode("utf-8"))

    # 中文：合法/畸形混排日志聚合为单条事件，校验键集、计数、行值、dropped 与 cursor 文件。
    def test_event_shape_cursor_and_state_keys(self):
        lines = [
            "garbage line without marker",
            COST_LINE,
            WL_LINE,
            FRESH_OK,
            FRESH_VETO,
            "PROTECTIVE_COST v=1 " + "x" * 600,
            ("PROTECTIVE_WATERLINE v=1 day=%s at=09:41:18 sym=600721.SH "
             "act=veto reason=above_water cost=9.17 line=8.39 last=8.55 "
             "note=\u4e2d\u6587" % DAY),
            ("PROTECTIVE_COST v=1 day=2026122 at=09:41:18 sym=600721.SH "
             "src=tp_plan raw=9.8 cost=9.17 qty=1100"),
            ("PROTECTIVE_COST v=1 day=%s at=9:41 sym=600721.SH "
             "src=tp_plan raw=9.8 cost=9.17 qty=1100" % DAY),
            ("PROTECTIVE_COST v=1 day=%s at=09:41:18 sym=600721.SH "
             "src=tp_plan cost=abc" % DAY),
            ("PROTECTIVE_COST v=1 day=%s at=09:41:18 "
             "src=tp_plan cost=9.17" % DAY),
            ("PROTECTIVE_COST v=2 day=%s at=09:41:18 sym=600721.SH "
             "src=tp_plan cost=9.17" % DAY),
            ("PROTECTIVE_COST v=1 day=%s at=09:41:18 sym=600721.SH|X "
             "src=tp_plan cost=9.17" % DAY),
        ]
        log_text = "\n".join(lines) + "\n"
        root, log, client, cursor = self._make_client(log_text, lambda *a: 200)
        events = client.build_events(types=["protective_diag"])
        self.assertEqual(len(events), 1)
        event = events[0]
        self.assertEqual(set(event.keys()), EVENT_KEYS)
        self.assertNotIn("rows", event)
        self.assertEqual(event["type"], "protective_diag")
        self.assertEqual(event["user_id"], "u_pd01")
        self.assertEqual(event["version"], 1)
        self.assertEqual(event["day"], DAY)
        self.assertEqual(event["at"], AT_ISO)
        self.assertEqual(event["counts"],
                         {"cost": 1, "waterline": 1, "fresh_check": 2, "veto": 1})
        self.assertEqual(event["more"], 0)
        # v=2 行不匹配 "v=1 " marker，按非诊断行忽略；其余 7 条畸形行计入 dropped。
        self.assertEqual(event["dropped"], 7)
        rows = event["protective_rows"]
        self.assertEqual(len(rows), 4)
        self.assertEqual([r["k"] for r in rows],
                         ["cost", "waterline", "fresh", "fresh"])
        for row in rows:
            self.assertEqual(set(row.keys()), ROW_KEYS)
            self.assertEqual(row["at"], "09:41:18")
        self.assertEqual(rows[0], {
            "k": "cost", "sym": "600721.SH", "leg": "-", "src": "tp_plan",
            "cost": 9.17, "line": "-", "last": "-", "fresh": "-",
            "result": "-", "reason": "-", "at": "09:41:18"})
        self.assertEqual(rows[1], {
            "k": "waterline", "sym": "600721.SH", "leg": "-", "src": "-",
            "cost": 9.17, "line": 8.39, "last": 8.55,
            "fresh": "-", "result": "veto", "reason": "above_water",
            "at": "09:41:18"})
        self.assertEqual(rows[2], {
            "k": "fresh", "sym": "600721.SH", "leg": "stop_loss", "src": "-",
            "cost": 9.17, "line": 8.39, "last": 8.47, "fresh": 8.54,
            "result": "ok", "reason": "-", "at": "09:41:18"})
        self.assertEqual(rows[3], {
            "k": "fresh", "sym": "600721.SH", "leg": "stop_loss", "src": "-",
            "cost": 9.17, "line": 8.39, "last": 8.47, "fresh": 8.54,
            "result": "veto", "reason": "protective_fresh_veto_recovered",
            "at": "09:41:18"})
        # 中文：build_events 只构造不落盘；run_once 成功后才写独立 cursor 文件。
        self.assertFalse(os.path.exists(cursor))
        self.assertFalse(os.path.exists(os.path.join(root, "uplink_state.json")))
        report = client.run_once(types=["protective_diag"])
        self.assertEqual(report["sent"], 1)
        self.assertTrue(os.path.exists(cursor))
        with open(cursor, encoding="utf-8") as fh:
            state = json.load(fh)
        self.assertEqual(set(state.keys()),
                         {"log_path", "log_mtime_ns", "offset", "updated_at"})
        self.assertEqual(state["log_path"], log)
        self.assertEqual(state["offset"], os.path.getsize(log))
        self.assertEqual(state["updated_at"], FIXED)
        raw_cursor = open(cursor, "rb").read()
        self.assertNotIn(SECRET.encode("utf-8"), raw_cursor)
        if os.name != "nt":
            self.assertEqual(os.stat(cursor).st_mode & 0o777, 0o600)
        # 中文：uplink_state.json 契约键集逐字不变，不含 protective_diag 状态。
        uplink_state = os.path.join(root, "uplink_state.json")
        with open(uplink_state, encoding="utf-8") as fh:
            doc = json.load(fh)
        self.assertEqual(set(doc.keys()), {
            "sent_hashes", "dead_hashes", "skips", "stats", "quarantined", "saved_at"})
        self.assertNotIn("protective_diag", json.dumps(doc))
        # 中文：不生成其它类型的 cursor/outbox 文件。
        for name in ("sell_obs_log_state.json", "rule_shadow_hits_log_state.json",
                     "minute_bars_log_state.json", "daily_bars_log_state.json",
                     "protective_diag_outbox.json", "protective_diag_queue.json"):
            self.assertFalse(os.path.exists(os.path.join(root, name)), name)
        # 中文：增量无新行时不产生事件、不重发。
        self.assertEqual(client.build_events(types=["protective_diag"]), [])
        report2 = client.run_once(types=["protective_diag"])
        self.assertEqual(report2["sent"], 0)
        self.assertEqual(report2["skipped_dupe"], 0)

    # 中文：最多保留最新 32 行、more 记省略数、计数覆盖全部解析行。
    def test_max_rows_and_more(self):
        lines = [
            ("PROTECTIVE_WATERLINE v=1 day=%s at=09:41:18 sym=%06d.SH "
             "act=veto reason=above_water cost=9.17 line=8.39 last=8.55"
             % (DAY, 600000 + i))
            for i in range(40)
        ]
        _root, _log, client, _cursor = self._make_client(
            "\n".join(lines) + "\n", lambda *a: 200)
        events = client.build_events(types=["protective_diag"])
        self.assertEqual(len(events), 1)
        event = events[0]
        rows = event["protective_rows"]
        self.assertEqual(len(rows), up.PROTECTIVE_DIAG_MAX_ROWS)
        self.assertEqual(event["more"], 8)
        self.assertEqual(event["dropped"], 0)
        self.assertEqual(event["counts"],
                         {"cost": 0, "waterline": 40, "fresh_check": 0, "veto": 0})
        self.assertEqual(rows[0]["sym"], "600008.SH")
        self.assertEqual(rows[-1]["sym"], "600039.SH")
        self.assertLessEqual(
            len(json.dumps(event, ensure_ascii=True)),
            up.PROTECTIVE_DIAG_MAX_BYTES)

    # 中文：增量扫描仅聚合新追加行；最新 day 跟随新行；截断时从头重扫。
    def test_incremental_scan_and_truncate_reset(self):
        _root, log, client, cursor = self._make_client(
            COST_LINE + "\n" + WL_LINE + "\n", lambda *a: 200)
        report = client.run_once(types=["protective_diag"])
        self.assertEqual(report["sent"], 1)
        with open(cursor, encoding="utf-8") as fh:
            offset1 = json.load(fh)["offset"]
        self.assertEqual(offset1, os.path.getsize(log))
        self._append(log, FRESH_OK + "\n")
        events = client.build_events(types=["protective_diag"])
        self.assertEqual(len(events), 1)
        event = events[0]
        self.assertEqual(event["day"], DAY)
        self.assertEqual(event["counts"],
                         {"cost": 0, "waterline": 0, "fresh_check": 1, "veto": 0})
        self.assertEqual([r["k"] for r in event["protective_rows"]], ["fresh"])
        report2 = client.run_once(types=["protective_diag"])
        self.assertEqual(report2["sent"], 1)
        # 新一天的行把事件 day 推进到新行 day。
        next_day_line = WL_LINE.replace("day=%s" % DAY, "day=20261230")
        self._append(log, next_day_line + "\n")
        events = client.build_events(types=["protective_diag"])
        self.assertEqual(events[0]["day"], "20261230")
        self.assertEqual(events[0]["counts"]["waterline"], 1)
        # 中文：日志被截短 => size < offset 触发重定位，扫描新文件全部行。
        _write_bytes(log, FRESH_VETO + "\n")
        events = client.build_events(types=["protective_diag"])
        self.assertEqual(len(events), 1)
        self.assertEqual(events[0]["counts"],
                         {"cost": 0, "waterline": 0, "fresh_check": 1, "veto": 1})
        self.assertEqual(events[0]["dropped"], 0)

    # 中文：同内容重复上行被 seen 去重，但 cursor 仍推进到新日志末尾。
    def test_same_content_second_time_not_resent(self):
        _root, log, client, cursor = self._make_client(
            COST_LINE + "\n", lambda *a: 200)
        self.assertEqual(client.run_once(types=["protective_diag"])["sent"], 1)
        self._append(log, COST_LINE + "\n")
        report = client.run_once(types=["protective_diag"])
        self.assertEqual(report["sent"], 0)
        self.assertEqual(report["skipped_dupe"], 1)
        with open(cursor, encoding="utf-8") as fh:
            state = json.load(fh)
        self.assertEqual(state["offset"], os.path.getsize(log))

    # 中文：retry 不推进 cursor，重试成功后才推进；400 死信推进 cursor。
    def test_retry_does_not_advance_and_sent_does(self):
        _root, log, client, cursor = self._make_client(
            COST_LINE + "\n", lambda *a: 500)
        report = client.run_once(types=["protective_diag"])
        self.assertEqual(report["retry"], 1)
        self.assertFalse(os.path.exists(cursor))
        self.assertEqual(len(client._retry), 1)
        client._opener = lambda *a: 200
        report2 = client.run_once(types=["protective_diag"])
        self.assertEqual(report2["sent"], 1)
        self.assertTrue(os.path.exists(cursor))
        with open(cursor, encoding="utf-8") as fh:
            state = json.load(fh)
        self.assertEqual(state["offset"], os.path.getsize(log))
        self.assertEqual(state["log_path"], log)
        self.assertEqual(len(client._retry), 0)

    def test_dead_advances_cursor(self):
        _root, log, client, cursor = self._make_client(
            COST_LINE + "\n", lambda *a: 400)
        report = client.run_once(types=["protective_diag"])
        self.assertEqual(report["dead"], 1)
        self.assertTrue(os.path.exists(cursor))
        with open(cursor, encoding="utf-8") as fh:
            state = json.load(fh)
        self.assertEqual(state["offset"], os.path.getsize(log))

    # 中文：无匹配行/只有畸形行时仍设置 target，并允许 run_once 推进 cursor。
    def test_no_target_event_with_target_set_advances(self):
        _root, log, client, cursor = self._make_client(
            "plain log line\n", lambda *a: 200)
        self.assertEqual(client.build_events(types=["protective_diag"]), [])
        self.assertIsNotNone(client._protective_diag_target)
        report = client.run_once(types=["protective_diag"])
        self.assertEqual(report["sent"], 0)
        self.assertTrue(os.path.exists(cursor))
        with open(cursor, encoding="utf-8") as fh:
            state = json.load(fh)
        self.assertEqual(state["offset"], os.path.getsize(log))
        # 中文：只有畸形行时 dropped>0 也仍产出事件，且 cursor 推进。
        _root2, log2, client2, cursor2 = self._make_client(
            "PROTECTIVE_COST v=1 day=2026122 at=09:41:18 sym=600721.SH "
            "src=tp_plan cost=9.17\n", lambda *a: 200)
        events2 = client2.build_events(types=["protective_diag"])
        self.assertEqual(len(events2), 1)
        self.assertEqual(events2[0]["protective_rows"], [])
        self.assertEqual(events2[0]["dropped"], 1)
        self.assertEqual(events2[0]["counts"],
                         {"cost": 0, "waterline": 0, "fresh_check": 0, "veto": 0})
        report2 = client2.run_once(types=["protective_diag"])
        self.assertEqual(report2["sent"], 1)
        self.assertTrue(os.path.exists(cursor2))

    # 中文：无完整换行或读失败时不设 target、不推进 cursor。
    def test_no_newline_or_read_failure_does_not_advance(self):
        _root, log, client, cursor = self._make_client(
            COST_LINE, lambda *a: 200)
        self.assertEqual(client.build_events(types=["protective_diag"]), [])
        self.assertIsNone(client._protective_diag_target)
        client.run_once(types=["protective_diag"])
        self.assertFalse(os.path.exists(cursor))
        self._append(log, "\n")
        report = client.run_once(types=["protective_diag"])
        self.assertEqual(report["sent"], 1)
        self.assertTrue(os.path.exists(cursor))
        # 中文：日志路径被目录顶替 => open 抛 OSError，不设 target 不推进。
        os.remove(log)
        os.makedirs(log)
        events = client.build_events(types=["protective_diag"])
        self.assertEqual(events, [])
        self.assertIsNone(client._protective_diag_target)
        old_cursor = open(cursor, encoding="utf-8").read()
        client.run_once(types=["protective_diag"])
        self.assertEqual(open(cursor, encoding="utf-8").read(), old_cursor)

    # 中文：build_events 默认包含、显式 types 过滤；force 不重放。
    def test_type_filters_and_force_no_replay(self):
        _root, log, client, cursor = self._make_client(
            COST_LINE + "\n", lambda *a: 200)
        all_types = [e.get("type") for e in client.build_events(types=None)]
        self.assertIn("protective_diag", all_types)
        watch_types = [e.get("type") for e in client.build_events(
            types=["holdings_watch"])]
        self.assertNotIn("protective_diag", watch_types)
        explicit = [e.get("type") for e in client.build_events(
            types=["protective_diag"])]
        self.assertEqual(explicit, ["protective_diag"])
        rule_types = [e.get("type") for e in client.build_events(
            types=["rule_shadow_hits"])]
        self.assertNotIn("protective_diag", rule_types)
        # 中文：首次 run_once 发送；追加同内容后 force=True 也不重放。
        self.assertEqual(client.run_once(types=["protective_diag"])["sent"], 1)
        self._append(log, COST_LINE + "\n")
        report = client.run_once(force=True, types=["protective_diag"])
        self.assertEqual(report["sent"], 0)
        self.assertEqual(report["forced"], 0)
        self.assertEqual(report["skipped_dupe"], 1)

    # 中文：独立 cursor 不被其它类型混用/覆盖，损坏 cursor 按空态起步。
    def test_cursor_independent_and_corrupt_starts_empty(self):
        root, log, client, cursor = self._make_client(
            COST_LINE + "\n" + RULE_LINE + "\n", lambda *a: 200)
        self.assertEqual(
            client.run_once(types=["protective_diag"])["sent"], 1)
        rule_cursor = os.path.join(root, "rule_shadow_hits_log_state.json")
        self.assertFalse(os.path.exists(rule_cursor))
        self.assertEqual(
            client.run_once(types=["rule_shadow_hits"])["sent"], 1)
        self.assertTrue(os.path.exists(rule_cursor))
        self.assertTrue(os.path.exists(cursor))
        with open(cursor, encoding="utf-8") as fh:
            pstate = json.load(fh)
        with open(rule_cursor, encoding="utf-8") as fh:
            rstate = json.load(fh)
        self.assertEqual(set(pstate.keys()),
                         {"log_path", "log_mtime_ns", "offset", "updated_at"})
        self.assertEqual(pstate["offset"], os.path.getsize(log))
        self.assertEqual(rstate["offset"], os.path.getsize(log))
        # 中文：损坏 protective cursor 文件 => 新一轮按空态起步重扫尾部。
        _write_bytes(cursor, "{not-json")
        client2 = up.ReportUplink(
            os.path.join(root, "config.xt.json"), now_fn=lambda: FIXED,
            opener=lambda *a: 200)
        self.assertEqual(client2.protective_diag_cursor, {
            "log_path": "", "log_mtime_ns": 0, "offset": 0, "updated_at": 0.0})
        events = client2.build_events(types=["protective_diag"])
        self.assertEqual(len(events), 1)
        self.assertEqual(events[0]["counts"]["cost"], 1)


class ProtectiveDiagContractTest(unittest.TestCase):
    # 中文：golden 登记 protective_diag 发出键/消费键/信封子集，且不含保留的 rows 键。
    def test_emitted_keys_match_golden_and_envelope(self):
        with open(GOLDEN_PATH, encoding="utf-8") as fh:
            golden = json.load(fh)
        self.assertIn("protective_diag",
                      golden["report_uplink_emitted_fields"])
        emitted = set(golden["report_uplink_emitted_fields"]["protective_diag"])
        self.assertEqual(emitted, EVENT_KEYS)
        consumed = set(golden["consumed_by_event"]["protective_diag"])
        self.assertEqual(consumed, {
            "at", "counts", "day", "dropped", "more", "protective_rows",
            "version"})
        self.assertTrue(consumed <= emitted)
        self.assertTrue(emitted <= set(golden["report_event_fields"]))
        self.assertNotIn("rows", emitted)
        self.assertIn("protective_rows", emitted)
        self.assertIn("protective_rows", golden["report_event_fields"])


if __name__ == "__main__":
    unittest.main()
