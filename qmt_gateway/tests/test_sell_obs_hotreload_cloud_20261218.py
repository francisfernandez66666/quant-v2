# test_sell_obs_hotreload_cloud_20261218.py — §SELL-OBS-HOTRELOAD 云端注入与盒端上行腿。
#
# 只验证热更 loader 的 fail-closed 与上行事件/cursor 契约；不连生产、不写密钥。
import contextlib
import hashlib
import importlib.util
import io
import json
import os
import re
import shutil
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from unittest import mock

GW_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(GW_DIR)
sys.path.insert(0, GW_DIR)

import report_uplink as up

_SPEC = importlib.util.spec_from_file_location(
    "carrier_hot_reload_sell_obs", os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py"))
hot = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(hot)

BJ = timezone(timedelta(hours=8))
FIXED = datetime(2026, 12, 18, 10, 0, tzinfo=BJ).timestamp()
DAY = "20261218"
SNAP = "SELL_OBS_SNAP v=1 day=%s at=%d n=0" % (DAY, int(FIXED))


class SellObsHotReloadCloudTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.path = os.path.join(self.tmp.name, "sell_obs_snapshot.json")
        self.now = datetime.fromtimestamp(FIXED, tz=timezone.utc)
        self.params = {"sell_obs_restore_max_age_sec": 600}

    def _write(self, day=DAY, received=None, snapshot=SNAP):
        doc = {"day": day, "at": datetime.fromtimestamp(FIXED, BJ).isoformat(),
               "received_at": (received or self.now).isoformat(),
               "strategy_version": "vtest", "snapshot": snapshot}
        with open(self.path, "w", encoding="utf-8") as fh:
            json.dump(doc, fh)

    def test_runtime_key_and_static_negative(self):
        self.assertIn("sell_obs_snapshot", hot.RUNTIME_PARAM_KEYS)
        self.assertNotIn("sell_obs_snapshot", hot.RETIRED_PARAM_KEYS)
        src = open(os.path.join(REPO, "qmt_gateway", "local_executor_params.json"),
                   encoding="utf-8").read()
        self.assertNotIn('"sell_obs_snapshot"', src)
        self.assertIn('"sell_obs_restore_max_age_sec": 600', src)

    def test_loader_fresh_and_fail_closed(self):
        # 中文：热更 loader 与盒端上行事件/游标行为断言。
        self._write()
        text, reason, meta = hot.load_sell_obs_snapshot(self.params, now=self.now, path=self.path)
        self.assertEqual(reason, "ok")
        self.assertEqual(text, SNAP)
        self.assertEqual(meta["day"], DAY)
        for mutate in [
            lambda: self._write(day="20261219"),
            lambda: self._write(received=self.now - timedelta(seconds=601)),
            lambda: self._write(snapshot=SNAP.replace("n=0", "ok=0 reason=overflow")),
        ]:
            mutate()
            text, reason, _meta = hot.load_sell_obs_snapshot(
                self.params, now=self.now, path=self.path)
            self.assertIsNone(text)
            self.assertNotEqual(reason, "ok")
        self._write()
        self.params["sell_obs_restore_max_age_sec"] = 0
        text, reason, _meta = hot.load_sell_obs_snapshot(
            self.params, now=self.now, path=self.path)
        self.assertIsNone(text)
        self.assertEqual(reason, "knob")

    def test_loader_accepts_v2_snapshot(self):
        # v2 keeps the same envelope/positions; loader only checks the
        # SELL_OBS_SNAP prefix and day/at/n fields (no production change).
        v2 = ("SELL_OBS_SNAP v=2 day=%s at=%d n=2 "
              "e=stop_loss|300489.SZ|1000.0|2|9.0|9.5|1000.0|pending "
              "b=300489.SZ|1000.0|1060.0|2|new" % (DAY, int(FIXED)))
        self._write(snapshot=v2)
        text, reason, meta = hot.load_sell_obs_snapshot(
            self.params, now=self.now, path=self.path)
        self.assertEqual(reason, "ok")
        self.assertEqual(text, v2)
        self.assertEqual(meta["n"], 2)
        self.assertEqual(meta["day"], DAY)

    def test_uplink_advances_cursor_without_marker(self):
        # 中文：即使没有事件 marker，热更上行也推进 sell_obs 游标并落盘状态。
        root = self.tmp.name
        qmt = os.path.join(root, "QMT")
        log_dir = os.path.join(qmt, "userdata", "log")
        os.makedirs(log_dir)
        strategy = os.path.join(qmt, "python", "installed.py")
        os.makedirs(os.path.dirname(strategy))
        with open(strategy, "w", encoding="utf-8") as fh:
            fh.write('STRATEGY_VERSION = "vtest"\n')
        log = os.path.join(log_dir, "XtClient_FormulaOutput_20261218.log")
        with open(log, "w", encoding="utf-8") as fh:
            fh.write("garbage\n[local_strategy] no snapshot here\nnext line\n")
        cfg = os.path.join(root, "config.xt.json")
        with open(cfg, "w", encoding="utf-8") as fh:
            json.dump({"token": "fake", "user_id": "u_leg01",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_strategy_file": strategy,
                       "uplink_state_dir": root}, fh)
        client = up.ReportUplink(cfg, now_fn=lambda: FIXED, opener=lambda *a: 200)
        self.assertEqual(client.build_events(types=["sell_obs_snapshot"]), [])
        client.run_once(types=["sell_obs_snapshot"])
        cursor = os.path.join(root, "sell_obs_log_state.json")
        self.assertTrue(os.path.exists(cursor))
        state = json.load(open(cursor, encoding="utf-8"))
        self.assertEqual(state["log_path"], log)
        self.assertGreater(state["offset"], 0)
        self.assertNotIn("token", json.dumps(state))

    def test_uplink_event_shape_and_cursor(self):
        # 中文：热更 loader 与盒端上行事件/游标行为断言。
        root = self.tmp.name
        qmt = os.path.join(root, "QMT")
        log_dir = os.path.join(qmt, "userdata", "log")
        os.makedirs(log_dir)
        strategy = os.path.join(qmt, "python", "installed.py")
        os.makedirs(os.path.dirname(strategy))
        with open(strategy, "w", encoding="utf-8") as fh:
            fh.write('STRATEGY_VERSION = "vtest"\n')
        log = os.path.join(log_dir, "XtClient_FormulaOutput_20261218.log")
        with open(log, "w", encoding="utf-8") as fh:
            # 快照行后必须还有后续日志行：单行截断回归（旧实现会拼入后续文本被云端判 invalid）。
            fh.write("garbage\n[local_strategy] " + SNAP + "\nnext log line\ntrailing\n")
        cfg = os.path.join(root, "config.xt.json")
        with open(cfg, "w", encoding="utf-8") as fh:
            json.dump({"token": "fake", "user_id": "u_leg01",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_strategy_file": strategy,
                       "uplink_state_dir": root}, fh)
        client = up.ReportUplink(cfg, now_fn=lambda: FIXED, opener=lambda *a: 200)
        events = client.build_events(types=["sell_obs_snapshot"])
        self.assertEqual(len(events), 1)
        event = events[0]
        self.assertEqual(set(event.keys()),
                         {"type", "user_id", "day", "at", "strategy_version", "snapshot"})
        self.assertEqual(event["day"], DAY)
        self.assertEqual(event["snapshot"], SNAP)
        self.assertEqual(event["strategy_version"], "vtest")
        cursor = os.path.join(root, "sell_obs_log_state.json")
        self.assertFalse(os.path.exists(cursor))
        client.run_once(types=["sell_obs_snapshot"])
        self.assertTrue(os.path.exists(cursor))
        state = json.load(open(cursor, encoding="utf-8"))
        self.assertEqual(state["log_path"], log)
        self.assertGreater(state["offset"], 0)
        self.assertNotIn("token", json.dumps(state))
        if os.name != "nt":
            self.assertEqual(os.stat(cursor).st_mode & 0o777, 0o600)

    # ---- P1 2026-12-22：sell_obs 上行 cursor 推进边界 ----
    def _make_uplink_root(self, log_text, opener):
        root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, root, ignore_errors=True)
        qmt = os.path.join(root, "QMT")
        log_dir = os.path.join(qmt, "userdata", "log")
        os.makedirs(log_dir)
        strategy = os.path.join(qmt, "python", "installed.py")
        os.makedirs(os.path.dirname(strategy))
        with open(strategy, "w", encoding="utf-8") as fh:
            fh.write('STRATEGY_VERSION = "vtest"\n')
        log = os.path.join(log_dir, "XtClient_FormulaOutput_20261218.log")
        with open(log, "w", encoding="utf-8") as fh:
            fh.write(log_text)
        cfg = os.path.join(root, "config.xt.json")
        with open(cfg, "w", encoding="utf-8") as fh:
            json.dump({"token": "fake", "user_id": "u_leg01",
                       "report_url": "http://127.0.0.1:1",
                       "uplink_strategy_file": strategy,
                       "uplink_state_dir": root}, fh)
        client = up.ReportUplink(cfg, now_fn=lambda: FIXED, opener=opener)
        cursor = os.path.join(root, "sell_obs_log_state.json")
        return log, client, cursor

    def test_uplink_cursor_advances_without_marker_or_day_at(self):
        # 无 marker、marker 缺 day/at 都要推进 cursor（避免每轮重扫同一段）。
        cases = [
            "alpha\nbeta\ngamma\n",
            "garbage\n[local_strategy] SELL_OBS_SNAP v=1 at=1766023200 n=0\ntrailing\n",
            "garbage\n[local_strategy] SELL_OBS_SNAP v=1 day=20261218 n=0\ntrailing\n",
        ]
        for log_text in cases:
            log, client, cursor = self._make_uplink_root(log_text, lambda *a: 200)
            events = client.build_events(types=["sell_obs_snapshot"])
            self.assertEqual(events, [])
            client.run_once(types=["sell_obs_snapshot"])
            self.assertTrue(os.path.exists(cursor), log_text)
            state = json.load(open(cursor, encoding="utf-8"))
            self.assertEqual(state["offset"], os.path.getsize(log))
            self.assertEqual(state["log_path"], log)
            self.assertNotIn("token", json.dumps(state))

    def test_uplink_cursor_not_advanced_when_iso_beijing_raises(self):
        # at 超出时钟范围 → _iso_beijing 抛异常：不得推进 cursor（下一轮重修）。
        bad_snap = "SELL_OBS_SNAP v=1 day=20261218 at=999999999999999999999999 n=0"
        log_text = "garbage\n[local_strategy] " + bad_snap + "\nnext\n"
        log, client, cursor = self._make_uplink_root(log_text, lambda *a: 200)
        events = client.build_events(types=["sell_obs_snapshot"])
        self.assertEqual(events, [])
        client.run_once(types=["sell_obs_snapshot"])
        self.assertFalse(os.path.exists(cursor), "异常不得推进 cursor")

    # ---- SELL-OBS-SNAPFIX 2026-12-30：SOBF 分片重组 ----
    def _frag_lines(self, body, day=DAY, at=int(FIXED), chunk=72):
        ident = hashlib.sha256(body.encode("ascii")).hexdigest()[:8]
        chunks = [body[i:i + chunk] for i in range(0, len(body), chunk)]
        n = len(chunks)
        return ["[local_strategy] SOBF %s %s %s %d/%d %s" % (
            day, at, ident, idx, n, piece)
            for idx, piece in enumerate(chunks, 1)]

    def _long_snap(self, at=int(FIXED), extra="300489.SZ"):
        return ("SELL_OBS_SNAP v=2 day=%s at=%d n=3 "
                "e=stop_loss|%s|1000.0|2|9.0|9.5|1000.0|pending "
                "e=reduce|600519.SH|1000.0|2|9.0|9.5|1000.0|pending "
                "b=%s|1000.0|1060.0|2|new" % (DAY, at, extra, extra))

    def test_uplink_reassembles_sobf_group(self):
        """云端上行把连续 SOBF 分片重组为一条完整快照事件。"""
        body = self._long_snap()
        self.assertGreater(len(body), 112)
        frags = self._frag_lines(body)
        log_text = "garbage\n" + "\n".join(frags) + "\nnext line\n"
        log, client, cursor = self._make_uplink_root(log_text, lambda *a: 200)
        events = client.build_events(types=["sell_obs_snapshot"])
        self.assertEqual(len(events), 1)
        event = events[0]
        self.assertEqual(set(event.keys()),
                         {"type", "user_id", "day", "at", "strategy_version", "snapshot"})
        self.assertEqual(event["snapshot"], body)
        self.assertEqual(event["day"], DAY)
        self.assertEqual(event["strategy_version"], "vtest")
        client.run_once(types=["sell_obs_snapshot"])
        self.assertTrue(os.path.exists(cursor))
        state = json.load(open(cursor, encoding="utf-8"))
        self.assertEqual(state["offset"], os.path.getsize(log))

    def test_uplink_repairs_sobf_inserted_epoch_token(self):
        """QMT logger-injected 13-digit + '|' token is removed only when sha matches.
        中文：仅当分片 sha256[:8] 与 ident 匹配时才移除 QMT 注入的时间戳串。
        """
        body = self._long_snap()
        goods = self._frag_lines(body)
        self.assertGreater(len(goods), 2)
        _prefix, data = goods[1].split(" 2/", 1)
        _sep, rest = data.split(" ", 1)
        self.assertGreaterEqual(len(rest), 6)
        corrupted = goods[1][:-len(rest)] + rest[:6] + "1798609194807|" + rest[6:]
        log_text = "garbage\n" + goods[0] + "\n" + corrupted + "\n" + \
            "\n".join(goods[2:]) + "\nnext\n"
        log, client, cursor = self._make_uplink_root(log_text, lambda *a: 200)
        events = client.build_events(types=["sell_obs_snapshot"])
        self.assertEqual(len(events), 1)
        self.assertEqual(events[0]["snapshot"], body)
        client.run_once(types=["sell_obs_snapshot"])
        self.assertTrue(os.path.exists(cursor))
        # Non-token corruption cannot repair/hash-match -> fail closed (no event, cursor advances).
        bad_frag = goods[1][:-len(rest)] + rest[:6] + "1798609199999X" + rest[6:]
        bad_log = "garbage\n" + goods[0] + "\n" + bad_frag + "\n" + \
            "\n".join(goods[2:]) + "\nnext\n"
        log2, client2, cursor2 = self._make_uplink_root(bad_log, lambda *a: 200)
        self.assertEqual(client2.build_events(types=["sell_obs_snapshot"]), [])
        client2.run_once(types=["sell_obs_snapshot"])
        self.assertTrue(os.path.exists(cursor2))

    def test_uplink_last_complete_candidate_wins(self):
        old_body = self._long_snap(extra="000001.SZ")
        direct = SNAP
        new_body = self._long_snap(at=int(FIXED) + 5, extra="600519.SH")
        log_text = ("\n".join(self._frag_lines(old_body)) + "\n" +
                    "[local_strategy] " + direct + "\n" +
                    "\n".join(self._frag_lines(new_body, at=int(FIXED) + 5)) +
                    "\nnext\n")
        log, client, cursor = self._make_uplink_root(log_text, lambda *a: 200)
        events = client.build_events(types=["sell_obs_snapshot"])
        self.assertEqual(len(events), 1)
        self.assertEqual(events[0]["snapshot"], new_body)
        # direct after complete group is later and wins.
        log_text2 = ("\n".join(self._frag_lines(old_body)) + "\n" +
                     "[local_strategy] " + direct + "\ntrailing\n")
        log2, client2, _c2 = self._make_uplink_root(log_text2, lambda *a: 200)
        events2 = client2.build_events(types=["sell_obs_snapshot"])
        self.assertEqual(len(events2), 1)
        self.assertEqual(events2[0]["snapshot"], direct)

    def test_uplink_drops_malformed_or_incomplete_groups(self):
        """缺片/重复/错哈希/交错/非 ASCII 等畸形分片组一律丢弃并推进游标。"""
        body = self._long_snap()
        good = self._frag_lines(body)
        self.assertGreater(len(good), 2)
        bad_cases = {
            "missing_chunk": good[:1] + good[2:],
            "duplicate_chunk": [good[0]] + [good[0]] + good[1:],
            "bad_id": [ln.replace(
                hashlib.sha256(body.encode("ascii")).hexdigest()[:8], "zzzzzzzz", 1)
                for ln in good],
            "wrong_hash": [ln.replace(
                hashlib.sha256(body.encode("ascii")).hexdigest()[:8], "deadbeef", 1)
                for ln in good],
            "bad_data_len": [good[0][:-1] + "A" * 100] + good[1:],
            "bad_prefix": self._frag_lines(
                body.replace("SELL_OBS_SNAP v=2 ", "SELL_OBS_XXX v=2 ", 1)),
            "interleaved": ([good[0], good[0].replace("1/", "1/", 1)] +
                            good[1:]),
            "empty": [],
            "non_ascii": [good[0][:20] + "\x80" + good[0][21:]] + good[1:],
        }
        # 两组分片交错（A1 B1 A2 B2…）必须整体拒绝，不能拼错快照。
        other = self._long_snap(extra="600519.SH")
        other_frags = self._frag_lines(other)
        interleaved = []
        for i in range(max(len(good), len(other_frags))):
            if i < len(good):
                interleaved.append(good[i])
            if i < len(other_frags):
                interleaved.append(other_frags[i])
        bad_cases["interleaved_groups"] = interleaved
        for name, lines in bad_cases.items():
            log_text = "garbage\n" + "\n".join(lines) + ("\n" if lines else "") + "next\n"
            log, client, cursor = self._make_uplink_root(log_text, lambda *a: 200)
            events = client.build_events(types=["sell_obs_snapshot"])
            self.assertEqual(events, [], name)
            client.run_once(types=["sell_obs_snapshot"])
            self.assertTrue(os.path.exists(cursor), name)

    def test_uplink_complete_group_survives_incomplete_tail(self):
        body = self._long_snap()
        good = self._frag_lines(body)
        tail = good[:1]
        log_text = "\n".join(good) + "\n" + "\n".join(tail) + "\ntrailing\n"
        log, client, cursor = self._make_uplink_root(log_text, lambda *a: 200)
        events = client.build_events(types=["sell_obs_snapshot"])
        self.assertEqual(len(events), 1)
        self.assertEqual(events[0]["snapshot"], body)

    def test_uplink_cursor_not_advanced_on_retry_and_advanced_on_sent(self):
        log_text = "garbage\n[local_strategy] " + SNAP + "\nnext\n"
        log, client, cursor = self._make_uplink_root(log_text, lambda *a: 500)
        report = client.run_once(types=["sell_obs_snapshot"])
        self.assertEqual(report["retry"], 1)
        self.assertFalse(os.path.exists(cursor), "retry 不得推进 cursor")
        client._opener = lambda *a: 200
        report2 = client.run_once(types=["sell_obs_snapshot"])
        self.assertGreaterEqual(report2["sent"], 1)
        self.assertTrue(os.path.exists(cursor))
        state = json.load(open(cursor, encoding="utf-8"))
        self.assertEqual(state["offset"], os.path.getsize(log))
        self.assertEqual(state["log_path"], log)


_ENV_KEYS = ("CARRIER_BUILD_DIR", "QUANT_DATA_DIR", "LIVE_DB",
             "HOTRELOAD_STATE", "CARRIER_OUT_DIR", "ACCOUNT_UID")
HOTRELOAD = os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py")


def _load_hot(root):
    build = os.path.join(root, "carrier_build")
    os.makedirs(os.path.join(build, "qmt_gateway"), exist_ok=True)
    os.environ["CARRIER_BUILD_DIR"] = build
    os.environ["QUANT_DATA_DIR"] = root
    os.environ["LIVE_DB"] = os.path.join(root, "live.db")
    os.environ["HOTRELOAD_STATE"] = os.path.join(root, "state.sha")
    os.environ["CARRIER_OUT_DIR"] = os.path.join(root, "out")
    os.environ["ACCOUNT_UID"] = "u_sellobs_test"
    spec = importlib.util.spec_from_file_location("hotreload_sell_obs_%d" % id(root),
                                                  HOTRELOAD)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _run_side_effect(cmd, cwd=None):
    if isinstance(cmd, (list, tuple)) and len(cmd) > 1 and \
            cmd[1] == "scripts/build_local_executor.py":
        raise RuntimeError("bake reached")
    return mock.Mock(returncode=0, stdout="", stderr="")


class HotReloadSellObsInjectionTest(unittest.TestCase):
    """P1 2026-12-22：投递前有界刷新（force_report）与 fail-closed pop。"""

    def setUp(self):
        self._env_saved = {k: os.environ.get(k) for k in _ENV_KEYS}
        self.addCleanup(self._restore_env)
        self.root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.root, ignore_errors=True)
        self.mod = _load_hot(self.root)
        self.build = self.mod.BUILD_DIR
        self.params_path = os.path.join(self.build, "qmt_gateway",
                                        "local_executor_params.json")
        self.base_path = os.path.join(self.build, "qmt_gateway",
                                      self.mod.PARAMS_BASE_NAME)
        self.acct_dir = os.path.join(self.root, "accounts", self.mod.ACCOUNT_UID)
        os.makedirs(self.acct_dir, exist_ok=True)
        self.manifest_path = os.path.join(self.acct_dir, "carrier_manifest.json")
        self.snap_path = self.mod.SELL_OBS_SNAPSHOT_PATH
        self._write_manifest()
        self._write_params({"strategy_version": "v1-20261218",
                            "params": {"sell_obs_restore_max_age_sec": 600}})
        self._write_base({"params": {"sector_factor_enabled": True,
                                     "sector_factor_amp": 0.30}})
        self.mod.SELL_OBS_PRE_REFRESH_WAIT_SEC = 0.03
        self.mod.SELL_OBS_PRE_REFRESH_POLL_SEC = 0.005
        self.old_cwd = os.getcwd() if os.path.isdir(".") else REPO
        os.chdir(self.build)
        self.addCleanup(os.chdir, self.old_cwd)

    def _restore_env(self):
        for k, v in self._env_saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v

    def _write_params(self, doc):
        with open(self.params_path, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=True)

    def _params(self):
        with open(self.params_path, encoding="utf-8") as fh:
            return json.load(fh).get("params") or {}

    def _write_base(self, doc):
        with open(self.base_path, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=True)

    def _write_manifest(self, doc=None):
        with open(self.manifest_path, "w", encoding="utf-8") as fh:
            json.dump(doc or {"artifact_url": "http://127.0.0.1/leg/carrier/x",
                              "owner_user_id": self.mod.ACCOUNT_UID,
                              "strategy_version": "v1-20261218"}, fh)

    # 写入测试用 SELL_OBS 快照文件。
    def _write_snap(self, now=None, age_sec=0, ok=True):
        now = now or datetime.now(timezone.utc)
        day = now.astimezone(BJ).strftime("%Y%m%d")
        received = now - timedelta(seconds=age_sec)
        if ok:
            line = "SELL_OBS_SNAP v=1 day=%s at=%d n=0" % (day, int(now.timestamp()))
        else:
            line = "SELL_OBS_SNAP v=1 day=%s at=%d ok=0 reason=invalid" % (
                day, int(now.timestamp()))
        doc = {"day": day, "at": now.astimezone(BJ).isoformat(),
               "received_at": received.isoformat(),
               "strategy_version": "v1-20261218", "snapshot": line}
        with open(self.snap_path, "w", encoding="utf-8") as fh:
            json.dump(doc, fh)
        return line

    # 写入测试用共享层文件。
    def _write_shared(self):
        today = datetime.now(BJ).strftime("%Y%m%d")
        shared = {
            "shared_day": today, "shared_hash": "test",
            "precalc_meta": {}, "sector_map_meta": {},
            "params": {
                "precalc": {}, "sector_map": {},
                "sector_state": {}, "sector_state_map": {},
                "sector_state_day": today,
                "flow_snapshot": {},
                "side_policy": {"enabled": False, "day": today},
                "risk_list_dynamic": [],
                "risk_list_dynamic_day": today,
                "t_macro_market": {},
            },
        }
        with open(os.path.join(self.build, "qmt_gateway", "carrier_shared.json"),
                  "w", encoding="utf-8") as fh:
            json.dump(shared, fh, ensure_ascii=True)

    # 构造热更脚本所需的权限/云端打桩。
    def _patches(self):
        today = datetime.now(BJ).strftime("%Y%m%d")
        return {
            "publish_gateway_files": mock.Mock(return_value=None),
            "load_live": mock.Mock(return_value=(
                {"qmt": {"strategies": ["dragon"]}, "rules": {}},
                [{"id": "fac_1"}])),
            "extract_news_gate": mock.Mock(return_value=None),
            "extract_bearish": mock.Mock(return_value=[]),
            "extract_bullish": mock.Mock(return_value={}),
            "extract_signal_codes": mock.Mock(return_value=[]),
            "extract_buy_codes": mock.Mock(return_value=set()),
            "extract_score_rank": mock.Mock(return_value={}),
            "load_precalc": mock.Mock(return_value=({}, {})),
            "load_sector_map": mock.Mock(return_value=({}, {})),
            "bake_t_anchor_book": mock.Mock(return_value={}),
            "bake_t_macro": mock.Mock(return_value={}),
            "bake_asset_specs": mock.Mock(return_value=({}, [])),
            "bake_flow_snapshot": mock.Mock(return_value=({}, False)),
            "runtime_side_policy_enabled": mock.Mock(return_value=False),
            "reap_side_policy_requests": mock.Mock(return_value=None),
            "state_sha_read": mock.Mock(return_value=""),
            "state_sha_write": mock.Mock(return_value=None),
            "rebuild_snapshots": mock.Mock(return_value=([], [])),
            "bake_tp_plan": mock.Mock(return_value={}),
            "allocate_version": mock.Mock(return_value=("v2-20261222", None)),
            "release_version": mock.Mock(return_value=None),
            "restore_params_version": mock.Mock(return_value=None),
            "bake_sector_trend": mock.Mock(return_value=(today, {})),
            "_load_sector_map": mock.Mock(return_value={}),
            "apply_static_params_base": mock.Mock(return_value=0),
            "run": mock.Mock(side_effect=_run_side_effect),
        }

    def _run(self, extra_argv=None):
        self._write_shared()
        patches = self._patches()
        buf = io.StringIO()
        argv = ["hotreload", "--no-pregen"] + list(extra_argv or [])
        with contextlib.ExitStack() as stack:
            for name, value in patches.items():
                stack.enter_context(mock.patch.object(self.mod, name, value))
            with mock.patch.object(sys, "argv", argv):
                with contextlib.redirect_stdout(buf):
                    with self.assertRaises(RuntimeError):
                        self.mod._main_impl()
        return buf.getvalue()

    def test_pre_refresh_helper_fresh_timeout_and_eventual_refresh(self):
        now = datetime.now(timezone.utc)
        line = self._write_snap(now=now)
        params = {"sell_obs_restore_max_age_sec": 600}
        refreshed, wait, pending = self.mod.pre_refresh_sell_obs_snapshot(
            params, now=now, path=self.snap_path)
        self.assertEqual((refreshed, wait, pending), (0, 0.0, 0))
        self.assertNotIn("force_report", json.load(open(self.manifest_path)))
        # 缺失 → 置 force_report 且有界等待；超时返回 0（调用方照常投递）。
        os.remove(self.snap_path)
        t = [0.0]
        refreshed, wait, pending = self.mod.pre_refresh_sell_obs_snapshot(
            params, now=now, path=self.snap_path, wait_sec=0.5, poll_sec=0.1,
            sleep_fn=lambda dt: t.__setitem__(0, t[0] + dt),
            clock_fn=lambda: now, monotonic_fn=lambda: t[0])
        self.assertEqual(refreshed, 0)
        self.assertAlmostEqual(wait, 0.5)
        self.assertEqual(pending, 0)
        manifest = json.load(open(self.manifest_path))
        self.assertTrue(manifest.get("force_report"))
        self.assertIn("force_report_requested_at", manifest)
        self.assertEqual(manifest.get("owner_user_id"), self.mod.ACCOUNT_UID)
        # 等待期内刷新到新鲜快照 → 返回 1，仍由 loader 校验注入。
        self._write_manifest()
        wrote = [False]
        t2 = [0.0]

        def _sleep(dt):
            t2[0] += dt
            if not wrote[0]:
                wrote[0] = True
                self._write_snap(now=now)

        refreshed, wait, pending = self.mod.pre_refresh_sell_obs_snapshot(
            params, now=now, path=self.snap_path, wait_sec=1.0, poll_sec=0.1,
            sleep_fn=_sleep, clock_fn=lambda: now, monotonic_fn=lambda: t2[0])
        self.assertEqual(refreshed, 1)
        self.assertAlmostEqual(wait, 0.1)
        text, reason, _meta = self.mod.load_sell_obs_snapshot(
            params, now=now, path=self.snap_path)
        self.assertEqual(reason, "ok")
        self.assertEqual(text, line)

    def test_hotreload_injects_fresh_snapshot(self):
        line = self._write_snap()
        out = self._run()
        params = self._params()
        self.assertEqual(params.get("sell_obs_snapshot"), line)
        self.assertIn("HOTRELOAD_SELL_OBS_SNAPSHOT inject=1", out)
        self.assertNotIn("force_report", json.load(open(self.manifest_path)))

    # 快照缺失/过期/畸形时热更继续推进并 fail-closed 丢弃。
    def test_hotreload_proceeds_when_snapshot_missing_or_stale(self):
        for reason in ("missing", "stale", "invalid"):
            self._write_manifest()
            self._write_params({
                "strategy_version": "v1-20261218",
                "params": {"sell_obs_restore_max_age_sec": 600,
                           "sell_obs_snapshot": "SELL_OBS_SNAP old"}})
            if reason == "missing":
                if os.path.exists(self.snap_path):
                    os.remove(self.snap_path)
            elif reason == "stale":
                self._write_snap(age_sec=601)
            else:
                self._write_snap(ok=False)
            out = self._run()
            params = self._params()
            self.assertNotIn("sell_obs_snapshot", params,
                             "失败/过期必须 fail-closed pop: " + reason)
            self.assertIn("HOTRELOAD_SELL_OBS_SNAPSHOT proceed=1 reason=" + reason, out)
            manifest = json.load(open(self.manifest_path))
            self.assertTrue(manifest.get("force_report"), reason)
            self.assertEqual(manifest.get("owner_user_id"), self.mod.ACCOUNT_UID)

    def test_hotreload_force_path_uses_snapshot_helper(self):
        calls = []
        orig = self.mod.pre_refresh_sell_obs_snapshot

        def _spy(params, *a, **kw):
            calls.append(1)
            return orig(params, *a, **kw)

        line = self._write_snap()
        with mock.patch.object(self.mod, "pre_refresh_sell_obs_snapshot",
                               side_effect=_spy):
            out = self._run(["--force"])
        self.assertEqual(len(calls), 1)
        self.assertEqual(self._params().get("sell_obs_snapshot"), line)
        self.assertIn("HOTRELOAD_SELL_OBS_SNAPSHOT inject=1", out)
        # --force + 过期快照：同一 helper，proceed=1 + pop。
        calls.clear()
        self._write_manifest()
        self._write_params({
            "strategy_version": "v1-20261218",
            "params": {"sell_obs_restore_max_age_sec": 600,
                       "sell_obs_snapshot": "SELL_OBS_SNAP old"}})
        self._write_snap(age_sec=601)
        with mock.patch.object(self.mod, "pre_refresh_sell_obs_snapshot",
                               side_effect=_spy):
            out = self._run(["--force"])
        self.assertEqual(len(calls), 1)
        self.assertNotIn("sell_obs_snapshot", self._params())
        self.assertIn("HOTRELOAD_SELL_OBS_SNAPSHOT proceed=1 reason=stale", out)


if __name__ == "__main__":
    unittest.main()
