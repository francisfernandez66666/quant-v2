# -*- coding: utf-8 -*-
"""§RULE-SHADOW-HITS-CLOUD（2026-12-27）策略/上行/契约行为腿。

覆盖：
  1. 策略纯函数 `_rule_shadow_hits_encode`：格式、排序、白名单清洗、16 规则/6 码有界、
     2048 截断、n=0 不输出；
  2. 策略行为：shadow 命中继续更新旧计数/按规则计数/新 cloud 桶，旧日志两行保留且
     新 marker 每小时最多一条；
  3. report_uplink：独立 cursor/事件字段、无 marker/坏行推进边界、retry 不推进、
     sent/dead/seen 推进、T8/T10 过滤、不进入 FORCE/HOT、不改 uplink_state.json；
  4. golden 契约字段集。
"""
import importlib.util
import json
import os
import shutil
import sys
import tempfile
import types
import unittest
from datetime import datetime, timedelta, timezone

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
sys.path.insert(0, GW_DIR)

import report_uplink as up  # noqa: E402

_SPEC = importlib.util.spec_from_file_location(
    "qmt_strategy_rule_shadow_hits", os.path.join(GW_DIR, "qmt_internal_strategy.py"))
strat = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(strat)

GOLDEN_PATH = os.path.join(REPO, "qmt_gateway", "contract", "report_fields.json")
BJ = timezone(timedelta(hours=8))
DAY = "20261227"
AT_TS = int(datetime(2026, 12, 27, 10, 0, tzinfo=BJ).timestamp())
FIXED = float(AT_TS)
LINE = ("RULE_SHADOW_HITS v=1 day=%s at=%d n=3 codes=600519,000001 "
        "k=2 buy|fac_1|2 factor|fac_2|1 more=0" % (DAY, AT_TS))


# 中文：盒端 RULE_SHADOW_HITS 行编码契约测试（形状/排序/纯 ASCII/截断）。
class RuleShadowHitsEncodeTest(unittest.TestCase):
    def test_encode_shape_sort_and_ascii(self):
        cloud = {
            "n": 3,
            "codes": ["600519", "000001", "600519"],
            "rules": {
                ("factor", "fac_b"): {"kind": "factor", "rule_id": "fac_b", "n": 2},
                ("buy", "fac_a"): {"kind": "buy", "rule_id": "fac_a", "n": 1},
            },
        }
        line = strat._rule_shadow_hits_encode(
            "20261227", 1798339200, cloud)
        prefix = ("RULE_SHADOW_HITS v=1 day=20261227 at=1798339200 "
                  "n=3 codes=600519,000001 k=2 ")
        self.assertTrue(line.startswith(prefix), line)
        self.assertEqual(line, prefix + "buy|fac_a|1 factor|fac_b|2 more=0")
        self.assertTrue(all(ord(ch) < 128 for ch in line))
        self.assertLessEqual(len(line), 2048)

    def test_encode_sanitizes_invalid_chars(self):
        cloud = {
            "n": 2,
            "codes": ["600519", "bad code", "600519|X", "000001"],
            "rules": {
                ("bad kind", "id|bad"): {
                    "kind": "bad kind", "rule_id": "id|bad", "n": 2},
            },
        }
        line = strat._rule_shadow_hits_encode("20261227", 1, cloud)
        self.assertIn("codes=600519,000001 ", line)
        self.assertIn(" -|-|2 ", line)
        self.assertNotIn("bad", line)
        self.assertTrue(all(ord(ch) < 128 for ch in line))

    # 中文：规则与代码数量封顶，溢出计入 k/more 且不丢字段。
    def test_encode_caps_rules_and_codes(self):
        rules = {}
        for i in range(20):
            rules[("k", "r%02d" % i)] = {
                "kind": "k", "rule_id": "r%02d" % i, "n": 1}
        cloud = {
            "n": 20,
            "codes": ["c%02d" % i for i in range(10)],
            "rules": rules,
        }
        line = strat._rule_shadow_hits_encode("20261227", 1, cloud)
        parts = line.split(" ")
        self.assertTrue(parts[5].startswith("codes="))
        self.assertEqual(len(parts[5][6:].split(",")), 6)
        self.assertIn("k=16", parts)
        idx = parts.index("k=16")
        self.assertEqual(len(parts[idx + 1:]), 17)
        self.assertEqual(parts[-1], "more=4")
        self.assertEqual(parts[idx + 1], "k|r00|1")
        self.assertEqual(parts[idx + 16], "k|r15|1")

    # 中文：整行长度超过上限时截断规则并保持 ASCII 与可解析。
    def test_encode_truncates_to_max_chars(self):
        rules = {}
        for i in range(16):
            rid = "r%02d" % i + ("x" * 200)
            rules[("k", rid)] = {"kind": "k", "rule_id": rid, "n": 1}
        cloud = {"n": 16, "codes": ["600519"], "rules": rules}
        line = strat._rule_shadow_hits_encode("20261227", 1, cloud)
        self.assertLessEqual(len(line), 2048)
        self.assertTrue(all(ord(ch) < 128 for ch in line))
        parts = line.split(" ")
        ktok = [p for p in parts if p.startswith("k=")][0]
        k = int(ktok[2:])
        self.assertGreater(k, 0)
        self.assertLess(k, 16)
        self.assertEqual(parts[-1], "more=%d" % (16 - k))
        idx = parts.index(ktok)
        self.assertEqual(len(parts[idx + 1:-1]), k)

    def test_encode_zero_and_bad_inputs(self):
        self.assertEqual(strat._rule_shadow_hits_encode(
            "20261227", 1, {"n": 0, "codes": [], "rules": {}}), "")
        self.assertEqual(strat._rule_shadow_hits_encode(
            "20261227", 1, None), "")
        self.assertEqual(strat._rule_shadow_hits_encode(
            "20261227", 1, {"n": "bad"}), "")


# 中文：策略侧 shadow 命中分桶与每小时标记去重行为测试。
class RuleShadowHitsStrategyBehaviorTest(unittest.TestCase):
    def setUp(self):
        self.saved_state = dict(strat._STATE)
        self.saved_params = dict(strat.PARAMS)
        self.saved_now = strat._now_ts
        self.saved_log = strat._log
        strat._STATE.clear()
        strat._STATE.update({
            "cov_log_key": "",
            "bars_cov": {},
            "scan_sell_only": {},
            "sell_obs_counters": {},
            "budget_gate": {},
            "shadow_hits": {},
            "shadow_hits_by_rule": {},
            "shadow_hits_cloud": {"n": 0, "codes": [], "rules": {}},
            "round_errors": {},
            "pattern_pool": {},
            "warned": {},
        })
        strat.PARAMS.clear()

    def tearDown(self):
        strat._STATE.clear()
        strat._STATE.update(self.saved_state)
        strat.PARAMS.clear()
        strat.PARAMS.update(self.saved_params)
        strat._now_ts = self.saved_now
        strat._log = self.saved_log

    def _hit(self, code="600519", kind="factor", rule_id="fac_1"):
        summary = {"skipped": []}
        sig = {"short_code": code, "kind": kind, "rule_id": rule_id,
               "side": "buy"}
        result = strat._run_round_signal_precheck(
            sig, "shadow", code + ".SH", {}, DAY, summary, set(), set())
        return result, summary

    # 中文：买入前检查命中 shadow 规则时计数/代码/规则桶均更新且不抛异常。
    def test_signal_precheck_shadow_updates_all_buckets(self):
        result, summary = self._hit()
        self.assertIsNone(result)
        self.assertEqual(summary["skipped"],
                         [{"short": "600519", "reason": "rule_shadow"}])
        sh = strat._STATE["shadow_hits"]
        self.assertEqual(sh["n"], 1)
        self.assertEqual(sh["kind"], "factor")
        self.assertEqual(sh["rule_id"], "fac_1")
        self.assertEqual(sh["codes"], ["600519"])
        by_rule = strat._STATE["shadow_hits_by_rule"]
        self.assertEqual(by_rule[("factor", "fac_1")]["n"], 1)
        cloud = strat._STATE["shadow_hits_cloud"]
        self.assertEqual(cloud["n"], 1)
        self.assertEqual(cloud["codes"], ["600519"])
        self.assertEqual(cloud["rules"][("factor", "fac_1")]["n"], 1)
        self.assertEqual(cloud["rules"][("factor", "fac_1")]["kind"], "factor")
        self.assertEqual(cloud["rules"][("factor", "fac_1")]["rule_id"], "fac_1")
        self._hit()
        cloud = strat._STATE["shadow_hits_cloud"]
        self.assertEqual(cloud["n"], 2)
        self.assertEqual(cloud["codes"], ["600519"])
        self.assertEqual(cloud["rules"][("factor", "fac_1")]["n"], 2)

    def test_cloud_bucket_is_bounded(self):
        for i in range(17):
            self._hit(code="600%03d" % i, rule_id="r%02d" % i)
        cloud = strat._STATE["shadow_hits_cloud"]
        self.assertEqual(cloud["n"], 17)
        self.assertEqual(len(cloud["rules"]), 16)
        self.assertEqual(cloud["overflow"], 1)
        self.assertEqual(len(cloud["codes"]), 6)

    # 中文：每小时只追加最新标记，不删除旧日志行且同小时多次命中不重复打印。
    def test_log_hourly_keeps_old_lines_and_emits_marker_once_per_hour(self):
        lines = []
        strat._log = lambda text: lines.append(text)
        strat._now_ts = lambda: FIXED
        self._hit()
        self._hit()
        moment = types.SimpleNamespace(hour=10)
        strat._run_round_log_hourly(["600519.SH"], DAY, moment, 100000.0, 50000.0)
        markers = [ln for ln in lines if ln.startswith("RULE_SHADOW_HITS v=1 ")]
        self.assertEqual(len(markers), 1)
        self.assertIn("day=%s" % DAY, markers[0])
        self.assertIn("at=%d" % AT_TS, markers[0])
        self.assertIn("n=2", markers[0])
        self.assertIn("codes=600519", markers[0])
        self.assertIn("k=1", markers[0])
        self.assertIn("factor|fac_1|2", markers[0])
        old_lines = [ln for ln in lines if ln.startswith("rule_shadow_hits kind=")]
        self.assertEqual(len(old_lines), 2)
        self.assertTrue(any("codes=600519" in ln for ln in old_lines))
        self.assertTrue(any("rule_id=fac_1" in ln for ln in old_lines))
        self.assertTrue(all(ord(ch) < 128 for ch in markers[0]))
        self.assertEqual(strat._STATE["shadow_hits"], {})
        self.assertNotIn("shadow_hits_by_rule", strat._STATE)
        self.assertEqual(strat._STATE["shadow_hits_cloud"]["n"], 0)

        before = len(lines)
        strat._run_round_log_hourly(["600519.SH"], DAY, moment, 100000.0, 50000.0)
        self.assertEqual(len(lines), before)


# 中文：report_uplink 读取日志尾部、独立 cursor 与事件构造测试。
class RuleShadowHitsUplinkTest(unittest.TestCase):
    def _make_client(self, log_text, opener):
        root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, root, ignore_errors=True)
        qmt = os.path.join(root, "QMT")
        log_dir = os.path.join(qmt, "userdata", "log")
        os.makedirs(log_dir)
        strategy = os.path.join(qmt, "python", "installed.py")
        os.makedirs(os.path.dirname(strategy))
        with open(strategy, "w", encoding="utf-8") as fh:
            fh.write('STRATEGY_VERSION = "vtest"\n')
        log = os.path.join(log_dir, "XtClient_FormulaOutput_20261227.log")
        with open(log, "w", encoding="utf-8") as fh:
            fh.write(log_text)
        cfg = os.path.join(root, "config.xt.json")
        with open(cfg, "w", encoding="utf-8") as fh:
            json.dump({"token": "fake", "user_id": "u_rsh01",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_strategy_file": strategy,
                       "uplink_state_dir": root}, fh)
        client = up.ReportUplink(cfg, now_fn=lambda: FIXED, opener=opener)
        cursor = os.path.join(root, up.RULE_SHADOW_HITS_CURSOR_NAME)
        return root, log, client, cursor

    def test_constants_and_t10_exclusion(self):
        self.assertEqual(up.RULE_SHADOW_HITS_TYPE, "rule_shadow_hits")
        self.assertEqual(up.RULE_SHADOW_HITS_MARK, "RULE_SHADOW_HITS ")
        self.assertEqual(up.RULE_SHADOW_HITS_CURSOR_NAME,
                         "rule_shadow_hits_log_state.json")
        self.assertEqual(up.RULE_SHADOW_HITS_MAX_CHARS, 2048)
        self.assertNotIn(up.RULE_SHADOW_HITS_TYPE, up.FORCE_REPOST_TYPES)
        self.assertNotIn(up.RULE_SHADOW_HITS_TYPE, up.HOT_TYPES)

    # 中文：事件字段形状、独立 cursor 状态键与成功后的 cursor 提交位置。
    def test_event_shape_cursor_and_state_keys(self):
        log_text = "garbage\n[local_strategy] " + LINE + "\nnext log line\ntrailing\n"
        root, log, client, cursor = self._make_client(
            log_text, lambda *a: 200)
        events = client.build_events(types=["rule_shadow_hits"])
        self.assertEqual(len(events), 1)
        event = events[0]
        self.assertEqual(set(event.keys()), {
            "type", "user_id", "day", "at", "strategy_version", "snapshot"})
        self.assertEqual(event["type"], "rule_shadow_hits")
        self.assertEqual(event["user_id"], "u_rsh01")
        self.assertEqual(event["day"], DAY)
        self.assertEqual(event["at"], datetime.fromtimestamp(AT_TS, BJ).isoformat())
        self.assertEqual(event["strategy_version"], "vtest")
        self.assertEqual(event["snapshot"], LINE)
        self.assertFalse(os.path.exists(cursor))
        report = client.run_once(types=["rule_shadow_hits"])
        self.assertEqual(report["sent"], 1)
        self.assertTrue(os.path.exists(cursor))
        state = json.load(open(cursor, encoding="utf-8"))
        self.assertEqual(state["log_path"], log)
        self.assertEqual(state["offset"], os.path.getsize(log))
        self.assertNotIn("token", json.dumps(state))
        if os.name != "nt":
            self.assertEqual(os.stat(cursor).st_mode & 0o777, 0o600)
        uplink_state = os.path.join(root, "uplink_state.json")
        with open(uplink_state, encoding="utf-8") as fh:
            doc = json.load(fh)
        self.assertEqual(set(doc.keys()), {
            "sent_hashes", "dead_hashes", "skips", "stats", "saved_at", "quarantined"})
        self.assertNotIn("rule_shadow_hits", json.dumps(doc))
        # 独立于 sell_obs cursor：本用例不生成 sell_obs cursor 文件。
        self.assertFalse(os.path.exists(
            os.path.join(root, "sell_obs_log_state.json")))

    # 中文：按 type 过滤时仅返回请求类型，不影响其它上行事件。
    def test_build_events_type_filters(self):
        log_text = "garbage\n[local_strategy] " + LINE + "\nnext\n"
        _root, _log, client, _cursor = self._make_client(
            log_text, lambda *a: 200)
        types_all = [e.get("type") for e in client.build_events(types=None)]
        self.assertIn("rule_shadow_hits", types_all)
        types_watch = [e.get("type") for e in client.build_events(
            types=["holdings_watch"])]
        self.assertNotIn("rule_shadow_hits", types_watch)
        types_explicit = [e.get("type") for e in client.build_events(
            types=["rule_shadow_hits"])]
        self.assertEqual(types_explicit, ["rule_shadow_hits"])
        types_sell = [e.get("type") for e in client.build_events(
            types=["sell_obs_snapshot"])]
        self.assertNotIn("rule_shadow_hits", types_sell)

    # 中文：畸形/超长/时间异常行返回空事件并推进 cursor，避免死循环重放。
    def test_invalid_lines_return_empty_and_advance_cursor(self):
        huge_at = ("RULE_SHADOW_HITS v=1 day=%s at=999999999999999999999999 "
                   "n=1 codes=- k=0 more=0" % DAY)
        cases = [
            "alpha\nbeta\ngamma\n",
            "garbage\n[local_strategy] " + ("RULE_SHADOW_HITS v=1 " + "x" * 2100) + "\nnext\n",
            "garbage\n[local_strategy] RULE_SHADOW_HITS v=1 day=%s at=%d "
            "n=1 codes=- k=0 \u00e9\nnext\n" % (DAY, AT_TS),
            "garbage\n[local_strategy] RULE_SHADOW_HITS v=1 day=2026122 "
            "at=%d n=1 codes=- k=0\nnext\n" % AT_TS,
        ]
        for log_text in cases:
            _root, log, client, cursor = self._make_client(
                log_text, lambda *a: 200)
            self.assertEqual(client.build_events(types=["rule_shadow_hits"]), [])
            client.run_once(types=["rule_shadow_hits"])
            self.assertTrue(os.path.exists(cursor), log_text)
            state = json.load(open(cursor, encoding="utf-8"))
            self.assertEqual(state["offset"], os.path.getsize(log))
            self.assertEqual(state["log_path"], log)
        # _iso_beijing 失败与 sell_obs 一致：不推进 cursor。
        _root, _log, client, cursor = self._make_client(
            "garbage\n[local_strategy] " + huge_at + "\nnext\n", lambda *a: 200)
        self.assertEqual(client.build_events(types=["rule_shadow_hits"]), [])
        client.run_once(types=["rule_shadow_hits"])
        self.assertFalse(os.path.exists(cursor))

    def test_retry_does_not_advance_and_sent_does(self):
        log_text = "garbage\n[local_strategy] " + LINE + "\nnext\n"
        _root, log, client, cursor = self._make_client(
            log_text, lambda *a: 500)
        report = client.run_once(types=["rule_shadow_hits"])
        self.assertEqual(report["retry"], 1)
        self.assertFalse(os.path.exists(cursor))
        client._opener = lambda *a: 200
        report2 = client.run_once(types=["rule_shadow_hits"])
        self.assertGreaterEqual(report2["sent"], 1)
        self.assertTrue(os.path.exists(cursor))
        state = json.load(open(cursor, encoding="utf-8"))
        self.assertEqual(state["offset"], os.path.getsize(log))
        self.assertEqual(state["log_path"], log)

    def test_dead_advances_cursor(self):
        log_text = "garbage\n[local_strategy] " + LINE + "\nnext\n"
        _root, log, client, cursor = self._make_client(
            log_text, lambda *a: 400)
        report = client.run_once(types=["rule_shadow_hits"])
        self.assertEqual(report["dead"], 1)
        self.assertTrue(os.path.exists(cursor))
        state = json.load(open(cursor, encoding="utf-8"))
        self.assertEqual(state["offset"], os.path.getsize(log))


class RuleShadowHitsContractTest(unittest.TestCase):
    def test_golden_emitted_and_consumed_fields(self):
        with open(GOLDEN_PATH, encoding="utf-8") as fh:
            golden = json.load(fh)
        emitted = set(golden["report_uplink_emitted_fields"]["rule_shadow_hits"])
        consumed = set(golden["consumed_by_event"]["rule_shadow_hits"])
        self.assertEqual(emitted, {
            "type", "user_id", "day", "at", "strategy_version", "snapshot"})
        self.assertEqual(consumed, {"at", "day", "snapshot", "strategy_version"})
        self.assertTrue(consumed <= emitted)
        self.assertTrue(consumed <= set(golden["report_event_fields"]))
        self.assertTrue(emitted <= set(golden["report_event_fields"]))


if __name__ == "__main__":
    unittest.main()
