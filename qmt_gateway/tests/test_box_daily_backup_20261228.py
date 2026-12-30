# test_box_daily_backup_20261228.py -- §DAILY-BARS-BOX hithink backup leg.
#
# Pure ASCII. Covers:
#   1) URL whitelist and fixed UTC+8 day helpers;
#   2) hithink payload/text parsing (GBK, JSONP, no volume multiplier,
#      need/today filters, malformed rows, sorting, err kinds);
#   3) collect() enable/need gates, gap triggers (fail_codes / pump grace),
#      filled dedupe, per-run/day caps, pacing sleep, 403/429/5xx/timeout
#      cooldown, deterministic spot check + drift, independent state file
#      per-day reset 0600, exception isolation and BUDGET footer.
import hashlib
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

import box_daily_backup as B  # noqa: E402

LOGGER_NAME = "qmt_gateway.box_daily_backup"
NOW = 1797900000.0  # 2026-12-22 08:40:00 UTC+8
DAY = "20261222"
GAP_DAY = "20261219"


def _jsonp(data, extra=""):
    body = 'quotebridge_v6_line_hs_000521_last({"data":"%s"%s})' % (data, extra)
    return body.encode("gbk")


def _payload(data, extra=None):
    doc = {"data": data}
    if extra:
        doc.update(extra)
    return doc


class _HttpErr(Exception):
    def __init__(self, code):
        super(_HttpErr, self).__init__("http %s" % code)
        self.code = code


class _Clock(object):
    def __init__(self, start):
        self.t = float(start)
        self.sleeps = []

    def now(self):
        return self.t

    def sleep(self, dt):
        self.sleeps.append(float(dt))
        self.t += float(dt)


class _Opener(object):
    def __init__(self, responder):
        self.responder = responder
        self.calls = []

    def __call__(self, url, timeout):
        self.calls.append((url, timeout))
        if isinstance(self.responder, Exception):
            raise self.responder
        if callable(self.responder):
            return self.responder(url, timeout)
        return self.responder


class BoxDailyBackupParseTest(unittest.TestCase):
    def test_constants_defaults(self):
        # D9: module-side default off; env BOX_HITHINK_BACKUP=1 is the rollback.
        self.assertFalse(B.BOX_HITHINK_BACKUP)
        self.assertEqual(B.BOX_HITHINK_PER_RUN_MAX, 2)
        self.assertEqual(B.BOX_HITHINK_GAP_CODES_DAY_MAX, 40)
        self.assertEqual(B.BOX_HITHINK_REQUESTS_DAY_MAX, 120)
        self.assertEqual(B.BOX_HITHINK_SPOT_PER_DAY, 2)
        self.assertEqual(B.BOX_HITHINK_SPOT_DIFF_PCT, 1.0)
        self.assertEqual(B.BOX_HITHINK_GAP_GRACE_SEC, 600)
        self.assertEqual(B.BOX_HITHINK_COOLDOWN_SEC, 1800)
        self.assertEqual(B.BOX_HITHINK_COOLDOWN_FAILS, 2)
        self.assertEqual(B.BOX_HITHINK_TIMEOUT_STREAK, 3)
        self.assertEqual(B.BOX_HITHINK_MIN_INTERVAL_SEC, 1.2)
        self.assertEqual(B.BOX_HITHINK_STATE_NAME,
                         "box_daily_backup_state.json")

    # 锁定 URL 白名单：仅接受 d.10jqka.com.cn 固定模板与合法 A 股代码，拒绝任意外部 URL。
    def test_url_whitelist_and_invalid_codes(self):
        self.assertEqual(B.hithink_url("000521.SZ"),
                         "https://d.10jqka.com.cn/v6/line/hs_000521/01/last.js")
        self.assertEqual(B.hithink_url("600000.sh"),
                         "https://d.10jqka.com.cn/v6/line/hs_600000/01/last.js")
        self.assertEqual(B.hithink_url("830799.BJ"),
                         "https://d.10jqka.com.cn/v6/line/hs_830799/01/last.js")
        for bad in ("", None, "000521", "000521.HK", "BAD", "000521.SZ/../x"):
            self.assertEqual(B.hithink_url(bad), "", repr(bad))
        self.assertTrue(B.is_allowed_url(
            "https://d.10jqka.com.cn/v6/line/hs_000521/01/last.js"))
        for bad in ("http://d.10jqka.com.cn/v6/line/hs_000521/01/last.js",
                    "https://evil.example/v6/line/hs_000521/01/last.js",
                    "https://d.10jqka.com.cn/v6/line/hs_00052/01/last.js",
                    "https://d.10jqka.com.cn/v6/line/hs_000521/02/last.js",
                    "https://d.10jqka.com.cn/v6/line/hs_000521/01/last.js?x=1",
                    "", None):
            self.assertFalse(B.is_allowed_url(bad), repr(bad))

    def test_fixed_utc8_dates(self):
        self.assertEqual(B._beijing_day(1798389000), "20261228")
        self.assertEqual(B._beijing_day(1798387199), "20261227")
        self.assertEqual(B._beijing_day(NOW), DAY)
        self.assertEqual(B._day8("20261219"), "20261219")
        self.assertEqual(B._day8("2026-12-19"), "20261219")
        self.assertEqual(B._day8(20261219), "20261219")
        self.assertEqual(B._day8(NOW), DAY)
        self.assertEqual(B._day8(math_nan()), "")
        self.assertEqual(B._day8(1798389000), "20261228")
        self.assertEqual(B._day8(1798387199), "20261227")
        for bad in (None, True, False, "", "bad", 0, -1, "20260230"):
            self.assertEqual(B._day8(bad), "", repr(bad))

    # 锁定 hithink 解析：成交量已是股数不做倍数换算，异常行丢弃而不污染好行。
    def test_parse_payload_filters_and_no_volume_multiplier(self):
        data = ("20261218,9.0,9.5,8.5,9.2,111,1000;"
                "20261219,10.0,10.5,9.5,10.2,12345,126000;"
                "20261222,11.0,11.5,10.5,11.2,222,2000")
        rows, err = B.parse_hithink_payload(
            _payload(data), "000521.SZ", need_days=["20261219"],
            today_day=DAY)
        self.assertEqual(err, "")
        self.assertEqual(len(rows), 1)
        row = rows[0]
        self.assertEqual(row["code"], "000521.SZ")
        self.assertEqual(row["day"], "20261219")
        self.assertAlmostEqual(row["close"], 10.2)
        self.assertAlmostEqual(row["volume"], 12345.0)
        self.assertAlmostEqual(row["amount"], 126000.0)
        # All days sorted ascending when no need filter, today excluded.
        rows2, err2 = B.parse_hithink_payload(
            _payload(data), "000521.SZ", today_day=DAY)
        self.assertEqual(err2, "")
        self.assertEqual([r["day"] for r in rows2],
                         ["20261218", "20261219"])
        # today_day equal to row day excludes it.
        rows3, err3 = B.parse_hithink_payload(
            _payload("20261219,10,10.5,9.5,10.2,1,1"), "000521.SZ",
            today_day="20261219")
        self.assertEqual(rows3, [])
        self.assertEqual(err3, "empty")

    def test_parse_payload_drops_malformed_nonfinite_negative(self):
        data = ("bad,1,2,3,4,5,6;"
                "20261218,10,10.5,9.5,10.2;"
                "20261218,10,10.5,9.5,10.2,1,1;"
                "20261219,nan,10.5,9.5,10.2,1,1;"
                "20261219,0,10.5,9.5,10.2,1,1;"
                "20261219,10,10.05,9.5,10.5,1,1;"
                "20261219,10,10.5,9.5,10.2,-1,1;"
                "20261219,10,10.5,9.5,10.2,1,-1;"
                "20261220,10,10.5,9.5,10.2,1,")
        rows, err = B.parse_hithink_payload(_payload(data), "000521.SZ")
        self.assertEqual(err, "")
        self.assertEqual([r["day"] for r in rows], ["20261218", "20261220"])
        self.assertAlmostEqual(rows[1]["volume"], 1.0)
        # malformed payload shapes / empty data kinds
        self.assertEqual(B.parse_hithink_payload(None, "000521.SZ"),
                         ([], "shape"))
        self.assertEqual(B.parse_hithink_payload({}, "000521.SZ"),
                         ([], "shape"))
        self.assertEqual(B.parse_hithink_payload(
            {"data": 1}, "000521.SZ"), ([], "shape"))
        self.assertEqual(B.parse_hithink_payload(
            _payload(data), "BAD"), ([], "shape"))
        self.assertEqual(B.parse_hithink_payload(
            _payload(""), "000521.SZ"), ([], "empty"))
        self.assertEqual(B.parse_hithink_payload(
            _payload(data), "000521.SZ", need_days=[]), ([], "empty"))
        self.assertEqual(B.parse_hithink_payload(
            _payload("1,2,3,4,5,6"), "000521.SZ"), ([], "empty"))

    def test_parse_text_gbk_jsonp(self):
        text = _jsonp("20261219,10,10.5,9.5,10.2,12345,126000",
                      ', "name":"测试"').decode("gbk")
        rows, err = B.parse_hithink_text(text, "000521.SZ",
                                         need_days=[GAP_DAY],
                                         today_day=DAY)
        self.assertEqual(err, "")
        self.assertEqual(len(rows), 1)
        self.assertAlmostEqual(rows[0]["volume"], 12345.0)
        self.assertEqual(B.parse_hithink_text("no parens", "000521.SZ"),
                         ([], "parse"))
        self.assertEqual(B.parse_hithink_text("f({bad json})", "000521.SZ"),
                         ([], "parse"))
        self.assertEqual(B.parse_hithink_text(None, "000521.SZ"),
                         ([], "parse"))
        self.assertEqual(B.parse_hithink_text("f({})", "000521.SZ"),
                         ([], "shape"))


def math_nan():
    return float("nan")


class BoxDailyBackupCollectTest(unittest.TestCase):
    def setUp(self):
        # 先例 test_claim_release：同进程收集时其它模块 import 期 logging.disable(CRITICAL)，
        # 会遮蔽 assertLogs；每条用例独立复位并在清理时还原。
        prev_disable = logging.Logger.manager.disable
        logging.disable(logging.NOTSET)
        self.addCleanup(logging.disable, prev_disable)
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        # D9: collect tests exercise the enabled path via explicit env rollback.
        old_env = os.environ.get("BOX_HITHINK_BACKUP")
        os.environ["BOX_HITHINK_BACKUP"] = "1"
        if old_env is None:
            self.addCleanup(os.environ.pop, "BOX_HITHINK_BACKUP", None)
        else:
            self.addCleanup(os.environ.__setitem__,
                            "BOX_HITHINK_BACKUP", old_env)
        self.need = {
            "day": DAY, "basis": "front", "volume_unit": "share",
            "items": [{"code": "000521.SZ", "days": [GAP_DAY]}]}
        self.ok_payload = _jsonp(
            "%s,10.0,10.5,9.5,10.2,12345,126000" % GAP_DAY)

    def _logs(self):
        return self.assertLogs(LOGGER_NAME, level="WARNING")

    # 锁定 BOX_HITHINK_BACKUP 关态与非法 need 输入均直接跳过，不产生任何网络请求。
    def test_disabled_and_invalid_need_skip(self):
        old = os.environ.get("BOX_HITHINK_BACKUP")
        os.environ["BOX_HITHINK_BACKUP"] = "0"
        try:
            with self._logs() as cm:
                rows = B.collect(self.need, qmt_summary={"fail_codes":
                                                         ["000521.SZ"]},
                                 state_dir=self.dir, now_fn=lambda: NOW,
                                 opener=_Opener(self.ok_payload),
                                 sleep_fn=lambda dt: None)
            self.assertEqual(rows, [])
            self.assertTrue(any("BOX_HITHINK_SKIP reason=disabled" in l
                                for l in cm.output))
            self.assertFalse(os.path.exists(
                os.path.join(self.dir, B.BOX_HITHINK_STATE_NAME)))
        finally:
            if old is None:
                os.environ.pop("BOX_HITHINK_BACKUP", None)
            else:
                os.environ["BOX_HITHINK_BACKUP"] = old
        for need in (None, {}, {"basis": "back", "volume_unit": "share",
                                "items": []},
                     {"basis": "front", "volume_unit": "lot", "items": []},
                     {"basis": "front", "volume_unit": "share", "items": {}}):
            with self._logs() as cm:
                self.assertEqual(B.collect(
                    need, state_dir=self.dir, now_fn=lambda: NOW), [])
            self.assertTrue(any("reason=need_invalid" in l
                                for l in cm.output))
        with self._logs() as cm:
            self.assertEqual(B.collect(self.need, state_dir=self.dir,
                                       now_fn=lambda: NOW), [])
            self.assertTrue(any("reason=spot_no_candidate" in l
                                for l in cm.output))

    # 锁定 fail_codes 补缺与 filled_codes 去重：同一代码同日绝不重复拉取。
    def test_gap_fill_via_fail_codes_and_filled_dedupe(self):
        opener = _Opener(self.ok_payload)
        summary = {"fail_codes": ["000521.SZ"]}
        with self._logs() as cm:
            rows = B.collect(self.need, qmt_summary=summary,
                             state_dir=self.dir, now_fn=lambda: NOW,
                             opener=opener, sleep_fn=lambda dt: None)
        self.assertEqual(len(rows), 1)
        self.assertEqual(rows[0]["day"], GAP_DAY)
        self.assertAlmostEqual(rows[0]["close"], 10.2)
        self.assertAlmostEqual(rows[0]["volume"], 12345.0)
        self.assertEqual(len(opener.calls), 1)
        self.assertIn("v6/line/hs_000521/01/last.js", opener.calls[0][0])
        self.assertTrue(any("BOX_HITHINK_FETCH code=000521.SZ ok=1 rows=1" in l
                            for l in cm.output))
        self.assertTrue(any("BOX_HITHINK_BUDGET day=%s req=1 codes=1" % DAY in l
                            for l in cm.output))
        # Second call: filled_codes suppresses the fetch; only spot is checked.
        # 复读独立状态文件，确认已补代码写入 filled_codes 且日界一致。
        state_path = os.path.join(self.dir, B.BOX_HITHINK_STATE_NAME)
        state = json.load(open(state_path, encoding="utf-8"))
        self.assertEqual(state["day"], DAY)
        self.assertEqual(state["filled_codes"],
                         {"000521.SZ": [GAP_DAY]})
        self.assertEqual(state["requests"], 1)
        opener2 = _Opener(self.ok_payload)
        with self._logs() as cm2:
            rows2 = B.collect(self.need, qmt_summary=summary,
                              state_dir=self.dir, now_fn=lambda: NOW,
                              opener=opener2, sleep_fn=lambda dt: None)
        self.assertEqual(rows2, [])
        self.assertEqual(opener2.calls, [])
        state2 = json.load(open(state_path, encoding="utf-8"))
        self.assertEqual(state2["requests"], 1)
        if os.name != "nt":
            self.assertEqual(os.stat(state_path).st_mode & 0o777, 0o600)
        self.assertTrue(any("BOX_HITHINK_BUDGET" not in l for l in cm2.output))

    def test_gap_trigger_grace_window(self):
        summary = {"pump_seen": True}
        clock = _Clock(NOW)
        opener = _Opener(self.ok_payload)
        with self._logs() as cm:
            rows = B.collect(self.need, qmt_summary=summary,
                             state_dir=self.dir, now_fn=clock.now,
                             opener=opener, sleep_fn=clock.sleep)
        self.assertEqual(rows, [])
        self.assertEqual(opener.calls, [])
        state = json.load(open(os.path.join(
            self.dir, B.BOX_HITHINK_STATE_NAME), encoding="utf-8"))
        self.assertEqual(state["pump_first_ts"], NOW)
        # Before grace elapsed: still no fetch.
        clock.t = NOW + 599.0
        with self._logs():
            self.assertEqual(B.collect(
                self.need, qmt_summary=summary, state_dir=self.dir,
                now_fn=clock.now, opener=opener, sleep_fn=clock.sleep), [])
        self.assertEqual(opener.calls, [])
        # At/after grace: gap days missing from seen rows trigger fetch.
        clock.t = NOW + 600.0
        with self._logs() as cm2:
            rows2 = B.collect(self.need, qmt_summary=summary,
                              state_dir=self.dir, now_fn=clock.now,
                              opener=opener, sleep_fn=clock.sleep)
        self.assertEqual(len(rows2), 1)
        self.assertEqual(len(opener.calls), 1)
        self.assertTrue(any("BOX_HITHINK_FETCH code=000521.SZ ok=1" in l
                            for l in cm2.output))

    def test_qmt_seen_day_is_not_a_gap(self):
        summary = {"seen_rows": [{"code": "000521.SZ", "day": GAP_DAY,
                                  "close": 10.2}]}
        opener = _Opener(self.ok_payload)
        with self._logs() as cm:
            rows = B.collect(self.need, qmt_summary=summary,
                             state_dir=self.dir, now_fn=lambda: NOW,
                             opener=opener, sleep_fn=lambda dt: None)
        self.assertEqual(rows, [])
        # Gap fetch skipped; only the observation spot fetch ran and its
        # rows are never emitted.
        self.assertEqual(len(opener.calls), 1)
        self.assertFalse(any("BOX_HITHINK_FETCH" in l for l in cm.output))
        self.assertTrue(any("BOX_HITHINK_SPOT_RESULT" in l for l in cm.output))

    # 锁定单轮请求上限与最小间隔节流，防止上游重试风暴吃满盒端资源。
    def test_per_run_cap_and_pacing_sleep(self):
        need = {
            "day": DAY, "basis": "front", "volume_unit": "share",
            "items": [
                {"code": "000521.SZ", "days": [GAP_DAY]},
                {"code": "600000.SH", "days": [GAP_DAY]},
                {"code": "000002.SZ", "days": [GAP_DAY]},
            ]}
        summary = {"fail_codes": ["000521.SZ", "600000.SH", "000002.SZ"]}
        clock = _Clock(NOW)
        opener = _Opener(lambda url, timeout: _jsonp(
            "%s,10.0,10.5,9.5,10.2,100,1000" % GAP_DAY))
        with self._logs():
            rows1 = B.collect(need, qmt_summary=summary,
                              state_dir=self.dir, now_fn=clock.now,
                              opener=opener, sleep_fn=clock.sleep)
        self.assertEqual(len(rows1), 2)
        self.assertEqual(len(opener.calls), 2)
        self.assertEqual(len(clock.sleeps), 1)
        self.assertAlmostEqual(clock.sleeps[0], 1.2, places=6)
        state = json.load(open(os.path.join(
            self.dir, B.BOX_HITHINK_STATE_NAME), encoding="utf-8"))
        self.assertEqual(state["requests"], 2)
        self.assertEqual(len(state["attempted_codes"]), 2)
        # Next run picks up the third code.
        clock.t += 10.0
        with self._logs():
            rows2 = B.collect(need, qmt_summary=summary,
                              state_dir=self.dir, now_fn=clock.now,
                              opener=opener, sleep_fn=clock.sleep)
        self.assertEqual(len(rows2), 1)
        self.assertEqual(len(opener.calls), 3)

    # 锁定单日代码数与请求数双上限，超限后当日剩余轮次不再发起新请求。
    def test_day_caps_codes_and_requests(self):
        old_codes = os.environ.get("BOX_HITHINK_GAP_CODES_DAY_MAX")
        old_req = os.environ.get("BOX_HITHINK_REQUESTS_DAY_MAX")
        try:
            os.environ["BOX_HITHINK_GAP_CODES_DAY_MAX"] = "1"
            os.environ.pop("BOX_HITHINK_REQUESTS_DAY_MAX", None)
            need = {
                "day": DAY, "basis": "front", "volume_unit": "share",
                "items": [
                    {"code": "000521.SZ", "days": [GAP_DAY]},
                    {"code": "600000.SH", "days": [GAP_DAY]},
                ]}
            summary = {"fail_codes": ["000521.SZ", "600000.SH"]}
            opener = _Opener(lambda url, timeout: _jsonp(
                "%s,10.0,10.5,9.5,10.2,100,1000" % GAP_DAY))
            with self._logs() as cm:
                rows = B.collect(need, qmt_summary=summary,
                                 state_dir=self.dir, now_fn=lambda: NOW,
                                 opener=opener, sleep_fn=lambda dt: None)
            self.assertEqual(len(rows), 1)
            self.assertEqual(len(opener.calls), 1)
            self.assertTrue(any("reason=codes_day_max" in l
                                for l in cm.output))
            # requests_day_max path (fresh state dir)
            # 另起干净状态目录验证 requests_day_max 独立计数，避免与前一条用例互相污染。
            d2 = tempfile.mkdtemp()
            self.addCleanup(shutil.rmtree, d2, ignore_errors=True)
            os.environ.pop("BOX_HITHINK_GAP_CODES_DAY_MAX", None)
            os.environ["BOX_HITHINK_REQUESTS_DAY_MAX"] = "1"
            opener2 = _Opener(lambda url, timeout: _jsonp(
                "%s,10.0,10.5,9.5,10.2,100,1000" % GAP_DAY))
            with self._logs() as cm2:
                rows2 = B.collect(need, qmt_summary=summary,
                                  state_dir=d2, now_fn=lambda: NOW,
                                  opener=opener2, sleep_fn=lambda dt: None)
            self.assertEqual(len(rows2), 1)
            self.assertEqual(len(opener2.calls), 1)
            self.assertTrue(any("reason=requests_day_max" in l
                                for l in cm2.output))
        finally:
            if old_codes is None:
                os.environ.pop("BOX_HITHINK_GAP_CODES_DAY_MAX", None)
            else:
                os.environ["BOX_HITHINK_GAP_CODES_DAY_MAX"] = old_codes
            if old_req is None:
                os.environ.pop("BOX_HITHINK_REQUESTS_DAY_MAX", None)
            else:
                os.environ["BOX_HITHINK_REQUESTS_DAY_MAX"] = old_req

    # 锁定 403/429/5xx 均进入冷却，且连续超时达到阈值后同样冷却。
    def test_http_and_timeout_cooldown(self):
        for kind_code in (403, 429, 500):
            d = tempfile.mkdtemp()
            self.addCleanup(shutil.rmtree, d, ignore_errors=True)
            opener = _Opener(_HttpErr(kind_code))
            summary = {"fail_codes": ["000521.SZ"]}
            with self._logs() as cm1:
                self.assertEqual(B.collect(
                    self.need, qmt_summary=summary, state_dir=d,
                    now_fn=lambda: NOW, opener=opener,
                    sleep_fn=lambda dt: None), [])
            state = json.load(open(os.path.join(
                d, B.BOX_HITHINK_STATE_NAME), encoding="utf-8"))
            self.assertEqual(state.get("cooldown_until", 0.0), 0.0)
            self.assertEqual(state["fail_counts"],
                             {"http_%s" % kind_code: 1}
                             if kind_code != 500 else {"http_5xx": 1})
            with self._logs() as cm2:
                self.assertEqual(B.collect(
                    self.need, qmt_summary=summary, state_dir=d,
                    now_fn=lambda: NOW, opener=opener,
                    sleep_fn=lambda dt: None), [])
            state2 = json.load(open(os.path.join(
                d, B.BOX_HITHINK_STATE_NAME), encoding="utf-8"))
            self.assertAlmostEqual(state2["cooldown_until"], NOW + 1800.0)
            self.assertTrue(any("BOX_HITHINK_COOLDOWN until=" in l
                                for l in cm2.output))
            self.assertTrue(any("BOX_HITHINK_FETCH code=000521.SZ ok=0" in l
                                for l in cm2.output))
            # Inside cooldown: only BOX_HITHINK_COOLDOWN, zero fetches.
            opener3 = _Opener(self.ok_payload)
            with self._logs() as cm3:
                self.assertEqual(B.collect(
                    self.need, qmt_summary=summary, state_dir=d,
                    now_fn=lambda: NOW + 10.0, opener=opener3,
                    sleep_fn=lambda dt: None), [])
            self.assertEqual(opener3.calls, [])
            self.assertTrue(any("BOX_HITHINK_COOLDOWN" in l
                                for l in cm3.output))
            self.assertFalse(any("BOX_HITHINK_FETCH" in l
                                 for l in cm3.output))
        # timeout streak: 3 consecutive timeouts -> cooldown
        # 锁定三次连续超时触发冷却，确保网络异常不会在单轮内反复重试。
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d, ignore_errors=True)
        opener = _Opener(TimeoutError("timed out"))
        summary = {"fail_codes": ["000521.SZ"]}
        for i in range(3):
            with self._logs() as cm:
                self.assertEqual(B.collect(
                    self.need, qmt_summary=summary, state_dir=d,
                    now_fn=lambda: NOW, opener=opener,
                    sleep_fn=lambda dt: None), [])
        state = json.load(open(os.path.join(
            d, B.BOX_HITHINK_STATE_NAME), encoding="utf-8"))
        self.assertAlmostEqual(state["cooldown_until"], NOW + 1800.0)
        self.assertEqual(state["timeout_streak"], 0)
        self.assertTrue(any("BOX_HITHINK_COOLDOWN" in l
                            for l in cm.output))

    # 锁定每日确定性抽样比对：收盘价偏差超阈值才记 drift，容差内保持 0。
    def test_deterministic_spot_check_and_drift(self):
        codes = ["000002.SZ", "000521.SZ", "600000.SH"]
        need = {
            "day": DAY, "basis": "front", "volume_unit": "share",
            "items": [{"code": c, "days": [GAP_DAY]} for c in codes]}
        seen = [{"code": c, "day": GAP_DAY, "close": 10.0} for c in codes]
        expected = [c for _d, _i, c in sorted(
            (hashlib.sha256((DAY + "|" + c).encode("ascii")).hexdigest(),
             i, c) for i, c in enumerate(codes))][:2]
        opener = _Opener(_jsonp(
            "%s,10.0,11.0,9.5,11.0,100,1000" % GAP_DAY))
        with self._logs() as cm:
            rows = B.collect(need, qmt_summary={"seen_rows": seen},
                             state_dir=self.dir, now_fn=lambda: NOW,
                             opener=opener, sleep_fn=lambda dt: None)
        self.assertEqual(rows, [])
        self.assertEqual(len(opener.calls), 2)
        got_codes = [url.rsplit("hs_", 1)[1].split("/", 1)[0]
                     for url, _t in opener.calls]
        self.assertEqual(got_codes, [c[:6] for c in expected])
        logs = "\n".join(cm.output)
        self.assertIn("BOX_HITHINK_SPOT_CHECK", logs)
        self.assertIn("BOX_HITHINK_SPOT_RESULT", logs)
        state = json.load(open(os.path.join(
            self.dir, B.BOX_HITHINK_STATE_NAME), encoding="utf-8"))
        self.assertEqual(state["drift"], 1)
        self.assertEqual(sorted(state["spot_done"]), expected)
        self.assertEqual(sorted(state["spot"].keys()), expected)
        for meta in state["spot"].values():
            self.assertEqual(meta["ok"], 0)
            self.assertEqual(meta["diff_days"], 1)
            self.assertEqual(meta["checked"], 1)
        # Spot rows never leaked into the gap output.
        for code in expected:
            self.assertEqual(state["filled_codes"].get(code), None)
        # Second call same day: spot_done suppresses further spot requests.
        opener2 = _Opener(_jsonp(
            "%s,10.0,10.5,9.5,10.2,100,1000" % GAP_DAY))
        with self._logs():
            self.assertEqual(B.collect(
                need, qmt_summary={"seen_rows": seen}, state_dir=self.dir,
                now_fn=lambda: NOW + 5.0, opener=opener2,
                sleep_fn=lambda dt: None), [])
        self.assertEqual(opener2.calls, [])

    def test_spot_threshold_within_tolerance_ok(self):
        need = {
            "day": DAY, "basis": "front", "volume_unit": "share",
            "items": [{"code": "000521.SZ", "days": [GAP_DAY]}]}
        seen = [{"code": "000521.SZ", "day": GAP_DAY, "close": 10.0}]
        # 0.5% difference <= 1.0% threshold -> ok=1, drift stays 0.
        # 0.5% 差异未达 1.0% 抽样阈值，断言只记录 ok 而不累计漂移。
        opener = _Opener(_jsonp(
            "%s,10.0,10.05,9.5,10.05,100,1000" % GAP_DAY))
        with self._logs() as cm:
            self.assertEqual(B.collect(
                need, qmt_summary={"seen_rows": seen},
                state_dir=self.dir, now_fn=lambda: NOW, opener=opener,
                sleep_fn=lambda dt: None), [])
        state = json.load(open(os.path.join(
            self.dir, B.BOX_HITHINK_STATE_NAME), encoding="utf-8"))
        self.assertEqual(state["drift"], 0)
        meta = state["spot"]["000521.SZ"]
        self.assertEqual(meta["ok"], 1)
        self.assertEqual(meta["diff_days"], 0)
        self.assertTrue(any("BOX_HITHINK_SPOT_RESULT code=000521.SZ "
                            "checked=1 diff=0" in l for l in cm.output))

    def test_state_day_rollover_and_exception_isolation(self):
        summary = {"fail_codes": ["000521.SZ"]}
        with self._logs():
            B.collect(self.need, qmt_summary=summary, state_dir=self.dir,
                      now_fn=lambda: NOW, opener=_Opener(self.ok_payload),
                      sleep_fn=lambda dt: None)
        path = os.path.join(self.dir, B.BOX_HITHINK_STATE_NAME)
        state = json.load(open(path, encoding="utf-8"))
        self.assertEqual(state["day"], DAY)
        self.assertEqual(state["requests"], 1)
        # Next day resets counters on load (fresh default state).
        next_now = NOW + 86400.0
        with self._logs():
            B.collect(self.need, qmt_summary={"fail_codes": ["000521.SZ"]},
                      state_dir=self.dir, now_fn=lambda: next_now,
                      opener=_Opener(self.ok_payload),
                      sleep_fn=lambda dt: None)
        state2 = json.load(open(path, encoding="utf-8"))
        self.assertEqual(state2["day"], B._beijing_day(next_now))
        self.assertEqual(state2["requests"], 1)
        self.assertEqual(state2["filled_codes"],
                         {"000521.SZ": [GAP_DAY]})
        # Exception from opener is classified and never raised.
        d2 = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d2, ignore_errors=True)
        with self._logs() as cm:
            rows = B.collect(self.need, qmt_summary=summary,
                             state_dir=d2, now_fn=lambda: NOW,
                             opener=_Opener(RuntimeError("boom")),
                             sleep_fn=lambda dt: None)
        self.assertEqual(rows, [])
        self.assertTrue(any("err=network" in l for l in cm.output))
        # Unparseable bytes -> parse error, no raise.
        d3 = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d3, ignore_errors=True)
        with self._logs() as cm2:
            rows2 = B.collect(self.need, qmt_summary=summary,
                              state_dir=d3, now_fn=lambda: NOW,
                              opener=_Opener(b"not-jsonp"),
                              sleep_fn=lambda dt: None)
        self.assertEqual(rows2, [])
        self.assertTrue(any("err=parse" in l for l in cm2.output))
        # State write failure is swallowed.
        with self._logs() as cm3:
            rows3 = B.collect(
                self.need, qmt_summary=summary,
                state_dir=os.path.join(self.dir, "missing", "dir"),
                now_fn=lambda: NOW, opener=_Opener(self.ok_payload),
                sleep_fn=lambda dt: None)
            self.assertEqual(len(rows3), 1)
            self.assertTrue(any("state_write_failed" in l
                                for l in cm3.output))


if __name__ == "__main__":
    unittest.main()
