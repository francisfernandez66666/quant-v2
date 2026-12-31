# -*- coding: utf-8 -*-
"""§FLOW-INGEST-PUSH 采集端行为锁（qmt_gateway/flow_collector.py）。

钉住的是会真出网/真写盘的边界：
  * 窗口外零网络、不拿锁、不写状态；非交易日同北京日只探一次 control；
  * enabled=false 停取数/清未发队列/不发空快照；401/403/409 的正确停法；
  * 批次切分 <= 目标字节、progress 六键累计单调、失败保留 pending 可幂等重传；
  * token 只从 token_file 读、拒绝 --token、日志不落 token；
  * 只用 flow_proxy.fetch_fflow_now / fetch_clist_now（无缓存版本），不经过 relay；
  * --dry-run 不 POST、不写 state。
"""
import datetime
import io
import json
import os
import shutil
import sys
import tempfile
import unittest
from contextlib import redirect_stdout
from types import SimpleNamespace
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import flow_collector as fc  # noqa: E402
import flow_proxy  # noqa: E402

_TZ8 = datetime.timezone(datetime.timedelta(hours=8))
_TODAY = "20261218"
_NOW_SESSION = datetime.datetime(2026, 12, 18, 10, 0, tzinfo=_TZ8)
_NOW_FINAL = datetime.datetime(2026, 12, 18, 15, 40, tzinfo=_TZ8)

_FFLOW_OK = {
    "ok": True,
    "upstream_body": (
        '{"rc":0,"data":{"code":"1.000001","klines":['
        '"2026-12-18,-1000.0,200.0,-300.0,-400.0,500.0,-1.23"]}}'
    ),
}
_FFLOW_NO_PCT = {
    "ok": True,
    "upstream_body": '{"rc":0,"data":{"klines":["2026-12-18,-10.0,2.0,-3.0,-4.0,5.0"]}}',
}
_FFLOW_OLD = {
    "ok": True,
    "upstream_body": '{"rc":0,"data":{"klines":["2026-12-17,-10.0,2.0,-3.0,-4.0,5.0,1.0"]}}',
}
_FFLOW_DOWN = {"ok": False, "upstream_status": 502}


def _clist_payload(rows, total=None):
    return {
        "ok": True,
        "upstream_body": json.dumps({
            "rc": 0,
            "data": {"total": len(rows) if total is None else total, "diff": rows},
        }),
    }


def _sector_row(code="BK0420", name="汽车整车"):
    return {
        "f12": code, "f14": name, "f3": 123.0, "f6": 1000.0,
        "f62": -12.5, "f20": 5000.0, "f184": -2.34, "f104": 5, "f105": 2,
    }


def _ctrl_doc(**kw):
    doc = {
        "collector_id": "fc_test_collector",
        "name": "test",
        "enabled": True,
        "control_revision": 1,
        "max_body_bytes": 49152,
        "is_trading_day": True,
        "trade_date": _TODAY,
        "stock_universe": ["600000.SH", "000001.SZ"],
        "stock_universe_revision": "abc",
    }
    doc.update(kw)
    return doc


# 采集器测试共用夹具：隔离临时目录、默认配置与 capture 运行助手。
class _Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="flow_collector_")
        self.state_dir = os.path.join(self.tmp, "state")
        os.makedirs(self.state_dir, exist_ok=True)
        self.cfg = {
            "cloud_url": "https://cloud.example.test",
            "token_file": os.path.join(self.tmp, "flow_collector_token"),
            "state_dir": self.state_dir,
            "control_poll_sec": 30,
            "intraday_interval_sec": 60,
            "request_timeout_sec": 15,
            "max_body_bytes": 49152,
            "stock_batch_target_bytes": 45000,
            "consecutive_fetch_error_abort": 20,
            "run_windows": ["09:25-11:35", "12:55-15:05", "15:35-16:30"],
        }
        flow_proxy.clear_cache()

    def tearDown(self):
        shutil.rmtree(self.tmp, ignore_errors=True)

    def args(self, **kw):
        base = {"dry_run": False, "once": True, "verbose": False}
        base.update(kw)
        return SimpleNamespace(**base)

    def collector(self, now=_NOW_SESSION, token="fcol_test.secret", cfg=None, **args):
        return fc.Collector(cfg or self.cfg, token, self.args(**args), now)

    def run_capture(self, col):
        buf = io.StringIO()
        with redirect_stdout(buf):
            rc = col.run()
        return rc, buf.getvalue()

    def state_path(self):
        return os.path.join(self.state_dir, "collector_state.json")


class TestWindowAndSkip(_Base):
    def test_outside_window_zero_network_no_lock_no_state(self):
        col = self.collector(datetime.datetime(2026, 12, 18, 8, 0, tzinfo=_TZ8))
        with mock.patch.object(fc, "api_get", side_effect=AssertionError("network")), \
                mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=AssertionError("net")), \
                mock.patch.object(flow_proxy, "fetch_clist_now", side_effect=AssertionError("net")), \
                mock.patch.object(fc, "api_post", side_effect=AssertionError("post")):
            rc, out = self.run_capture(col)
        self.assertEqual(rc, 0)
        self.assertIn("FLOW_COLLECTOR window=outside exit", out)
        self.assertFalse(os.path.exists(self.state_path()))
        self.assertFalse(os.path.exists(os.path.join(self.state_dir, "flow_collector.lock")))

    def test_non_trading_day_probes_once_then_skips_same_day(self):
        col = self.collector()
        with mock.patch.object(fc, "api_get", return_value=_ctrl_doc(is_trading_day=False)) as get, \
                mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=AssertionError("net")), \
                mock.patch.object(fc, "api_post", side_effect=AssertionError("post")):
            rc, out = self.run_capture(col)
        self.assertEqual(rc, 0)
        self.assertEqual(get.call_count, 1)
        with open(self.state_path(), encoding="utf-8") as fh:
            st = json.load(fh)
        self.assertEqual(st.get("non_trading_skip_date"), _TODAY)

        col2 = self.collector()
        with mock.patch.object(fc, "api_get", side_effect=AssertionError("must not call")), \
                mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=AssertionError("net")):
            rc2, out2 = self.run_capture(col2)
        self.assertEqual(rc2, 0)
        self.assertIn("non_trading_skip_date", out2)

    def test_stale_lock_from_dead_pid_is_taken_over(self):
        lock = os.path.join(self.state_dir, "flow_collector.lock")
        with open(lock, "w", encoding="ascii") as fh:
            fh.write("999999999|1")
        col = self.collector()
        with mock.patch.object(fc, "_pid_alive", return_value=False), \
                mock.patch.object(fc, "api_get", return_value=_ctrl_doc(enabled=False)), \
                mock.patch.object(fc, "api_post", side_effect=AssertionError("post")):
            rc, out = self.run_capture(col)
        self.assertEqual(rc, 0)
        self.assertNotIn("SKIP busy=1", out)
        self.assertFalse(os.path.exists(lock))

    def test_busy_lock_skips_without_network_or_state(self):
        lock = os.path.join(self.state_dir, "flow_collector.lock")
        with open(lock, "w", encoding="ascii") as fh:
            fh.write("%d|1" % os.getpid())
        col = self.collector()
        with mock.patch.object(fc, "api_get", side_effect=AssertionError("network")):
            rc, out = self.run_capture(col)
        self.assertEqual(rc, 0)
        self.assertIn("SKIP busy=1", out)
        self.assertTrue(os.path.exists(lock))
        self.assertFalse(os.path.exists(self.state_path()))


# 控制面契约、禁用清理与窗口切换的队列行为。
class TestControlAndQueue(_Base):
    def test_enabled_false_clears_pending_and_never_fetches_or_posts(self):
        env = {"batch_id": "b_1", "snapshot_id": "s_1", "kind": "stock", "phase": "final",
               "trade_date": _TODAY, "seq": 0, "is_last": True, "payload": {"rows": []},
               "progress": {"codes_total": 1, "codes_no_data": 0, "codes_error": 0,
                            "skipped_bse": 0, "elapsed_sec": 0.0, "aborted_reason": ""}}
        fc.atomic_state(self.state_path(), {
            "pending_batches": [env], "window_key": _TODAY + "|w0",
            "last_result": {"stage": "stock_queued", "window_key": _TODAY + "|w2"},
        })
        col = self.collector()
        with mock.patch.object(fc, "api_get", return_value=_ctrl_doc(enabled=False)), \
                mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=AssertionError("net")), \
                mock.patch.object(flow_proxy, "fetch_clist_now", side_effect=AssertionError("net")), \
                mock.patch.object(fc, "api_post", side_effect=AssertionError("post")):
            rc, out = self.run_capture(col)
        self.assertEqual(rc, 0)
        with open(self.state_path(), encoding="utf-8") as fh:
            st = json.load(fh)
        self.assertEqual(st.get("pending_batches"), [])
        self.assertNotIn("last_result", st)
        self.assertIn("enabled=0", out)
        self.assertFalse(os.path.exists(os.path.join(self.tmp, "moneyflow_run.json")))

    def test_control_401_clears_pending_and_returns_unauthorized(self):
        fc.atomic_state(self.state_path(), {"pending_batches": [{"batch_id": "b_x"}],
                                            "window_key": _TODAY + "|w0"})
        col = self.collector()
        err = fc.urllib.error.HTTPError("https://x", 401, "unauth", {}, io.BytesIO(b"{}"))
        with mock.patch.object(fc, "api_get", side_effect=err), \
                mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=AssertionError("net")):
            rc, out = self.run_capture(col)
        self.assertEqual(rc, 1)
        with open(self.state_path(), encoding="utf-8") as fh:
            st = json.load(fh)
        self.assertEqual(st.get("pending_batches"), [])
        self.assertIn("control_unauthorized", out)

    def test_window_key_change_clears_pending_and_intraday_cycle(self):
        fc.atomic_state(self.state_path(), {"pending_batches": [{"batch_id": "b_old"}],
                                            "window_key": _TODAY + "|w0"})
        col = self.collector(datetime.datetime(2026, 12, 18, 13, 0, tzinfo=_TZ8))
        col.control = _ctrl_doc()
        col._intraday_cycle = {"market": ("b1", "s1")}
        with redirect_stdout(io.StringIO()) as buf:
            col.cleanup_window()
        self.assertEqual(col.state.get("pending_batches"), [])
        self.assertIsNone(col._intraday_cycle)
        self.assertIn("pending_cleared=1", buf.getvalue())

    def test_control_contract_mismatch_and_stale_fail_closed(self):
        col = self.collector()
        bad = _ctrl_doc(max_body_bytes=123)
        with mock.patch.object(fc, "api_get", return_value=bad), \
                mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=AssertionError("net")), \
                redirect_stdout(io.StringIO()) as buf:
            status = col.control_once()
        self.assertEqual(status, "retry")
        self.assertIsNone(col.control)
        self.assertIn("control_contract_mismatch", buf.getvalue())
        self.assertIn("control_stale stop_fetch=1", buf.getvalue())

        col2 = self.collector()
        with mock.patch.object(fc, "api_get", return_value=_ctrl_doc(collector_id="")), \
                mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=AssertionError("net")):
            self.assertEqual(col2.control_once(), "retry")
        self.assertIsNone(col2.control)


class TestParsersAndBuilders(_Base):
    def test_parse_fflow_row_seven_cols_and_missing_pct_is_null(self):
        row, st = fc.classify_fflow_row(_FFLOW_OK, _TODAY)
        self.assertEqual(st, "ok")
        self.assertEqual(row["date"], _TODAY)
        self.assertEqual(row["main_net"], -1000.0)
        self.assertEqual(row["main_pct"], -1.23)
        row2, st2 = fc.classify_fflow_row(_FFLOW_NO_PCT, _TODAY)
        self.assertEqual(st2, "ok")
        self.assertIsNone(row2["main_pct"])
        self.assertIsNone(fc.parse_fflow_row(_FFLOW_OLD, _TODAY))
        # Same derivation as backfill flowRow: amount = net/(pct/100); missing/zero pct -> None.
        self.assertAlmostEqual(
            fc.derive_stock_amount(row["main_net"], row["main_pct"]), 81300.81300813008, places=4)
        self.assertIsNone(fc.derive_stock_amount(-1000.0, None))
        self.assertIsNone(fc.derive_stock_amount(-1000.0, 0.0))
        self.assertIsNone(fc.derive_stock_amount(1000.0, -1.23))

    def test_parse_sector_rows_filters_bad_and_dedupes(self):
        rows = [
            _sector_row("BK0420", "汽车整车"),
            _sector_row("BK0420", "重复"),
            {"f12": "BAD", "f14": "坏码", "f3": 1, "f6": 1, "f62": 1, "f20": 1, "f184": 1},
            {"f12": "BK0999", "f14": "", "f3": 1, "f6": 1, "f62": 1, "f20": 1, "f184": 1},
            {"f12": "BK0500", "f14": "缺字段", "f3": 1},
        ]
        got, total = fc.parse_sector_rows(_clist_payload(rows))
        self.assertEqual(total, len(rows))
        self.assertEqual(len(got), 1)
        self.assertEqual(got[0]["code"], "BK0420")
        self.assertAlmostEqual(got[0]["change_pct"], 1.23)
        self.assertAlmostEqual(got[0]["flow_pct_bps"], -2.34)
        self.assertEqual(got[0]["limitup_cnt"], 2)

    # 板块接口分页按 total 校验并拒绝总数不一致。
    def test_sector_env_paginates_total_mismatch_raises(self):
        col = self.collector()
        pages = {
            1: _clist_payload([_sector_row("BK0420"), _sector_row("BK0421")], total=3),
            2: _clist_payload([_sector_row("BK0422")], total=3),
        }
        with mock.patch.object(flow_proxy, "fetch_clist_now", side_effect=lambda fs, f, pn, pz: pages[pn]) as fn:
            env = col._sector_env("intraday", _TODAY)
        self.assertEqual(fn.call_count, 2)
        self.assertEqual(env["payload"]["expected_total"], 3)
        self.assertEqual(len(env["payload"]["sectors"]), 3)
        self.assertEqual(env["phase"], "intraday")
        self.assertNotIn("progress", env)
        self.assertEqual(fn.call_args_list[0][0][0], "m:90+t:2")
        self.assertEqual(fn.call_args_list[0][0][3], 100)

        pages_bad = {
            1: _clist_payload([_sector_row("BK0420")], total=5),
            2: _clist_payload([], total=5),
        }
        with mock.patch.object(flow_proxy, "fetch_clist_now", side_effect=lambda fs, f, pn, pz: pages_bad[pn]):
            with self.assertRaises(RuntimeError):
                col._sector_env("intraday", _TODAY)
        with mock.patch.object(flow_proxy, "fetch_clist_now", return_value=_clist_payload([])):
            with self.assertRaises(RuntimeError):
                col._sector_env("intraday", _TODAY)

    def test_sector_envs_shard_by_target_size_and_keep_server_contract(self):
        rows = [_sector_row("BK%04d" % i, "板块名称%02d%s" % (i, "X" * 40)) for i in range(1, 31)]
        col = self.collector()
        col.cfg["stock_batch_target_bytes"] = 900
        with mock.patch.object(flow_proxy, "fetch_clist_now",
                               return_value=_clist_payload(rows, total=len(rows))):
            envs = col._sector_envs("intraday", _TODAY)
        self.assertGreater(len(envs), 1)
        self.assertEqual([e["seq"] for e in envs], list(range(len(envs))))
        self.assertEqual([e["is_last"] for e in envs], [False] * (len(envs) - 1) + [True])
        self.assertEqual(len({e["batch_id"] for e in envs}), len(envs))
        self.assertEqual(len({e["snapshot_id"] for e in envs}), 1)
        self.assertEqual(len({e["payload"]["expected_total"] for e in envs}), 1)
        self.assertEqual(envs[0]["payload"]["expected_total"], len(rows))
        seen = []
        for e in envs:
            self.assertLessEqual(fc.envelope_bytes(e), 900)
            self.assertTrue(e["payload"]["sectors"])
            self.assertEqual(e["kind"], "sector")
            self.assertEqual(e["phase"], "intraday")
            self.assertNotIn("progress", e)
            seen.extend(r["code"] for r in e["payload"]["sectors"])
        self.assertEqual(len(seen), len(rows))
        self.assertEqual(len(set(seen)), len(rows))

    # 盘中一腿失败不拖死另一腿：market 成功先传，sector 失败只记该腿。
    def test_intraday_market_uploaded_even_when_sector_fetch_fails(self):
        col = self.collector()
        posted = []

        def fake_post(cloud, path, token, env, timeout):
            posted.append(json.loads(fc.canonical_json(env)))
            return 200, {"ok": True, "duplicate": False, "complete": True,
                         "snapshot_id": env["snapshot_id"], "seq": env.get("seq", 0),
                         "batch_id": env["batch_id"]}

        with mock.patch.object(flow_proxy, "fetch_fflow_now", return_value=_FFLOW_OK), \
                mock.patch.object(flow_proxy, "fetch_clist_now", return_value=_FFLOW_DOWN), \
                mock.patch.object(fc, "api_post", side_effect=fake_post):
            res = col.run_intraday(_TODAY)
        self.assertEqual(res, "fetch_error")
        self.assertEqual([e["kind"] for e in posted], ["market"])
        self.assertEqual(col.consecutive_errors, 1)
        self.assertIsNone(col._intraday_cycle)
        self.assertEqual(col.state["pending_batches"], [])

    def test_intraday_sector_uploaded_even_when_market_fetch_fails(self):
        col = self.collector()
        posted = []

        def fake_post(cloud, path, token, env, timeout):
            posted.append(json.loads(fc.canonical_json(env)))
            return 200, {"ok": True, "duplicate": False, "complete": True,
                         "snapshot_id": env["snapshot_id"], "seq": env.get("seq", 0),
                         "batch_id": env["batch_id"]}

        with mock.patch.object(flow_proxy, "fetch_fflow_now", return_value=_FFLOW_DOWN), \
                mock.patch.object(flow_proxy, "fetch_clist_now",
                                  return_value=_clist_payload([_sector_row()])), \
                mock.patch.object(fc, "api_post", side_effect=fake_post):
            res = col.run_intraday(_TODAY)
        self.assertEqual(res, "fetch_error")
        self.assertEqual([e["kind"] for e in posted], ["sector"])
        self.assertEqual(col.consecutive_errors, 1)
        self.assertIsNone(col._intraday_cycle)

    # 服务端 409/422 后必须丢掉旧 cycle，下一轮换新 snapshot_id/batch_id，
    # 否则复用的旧 id 会继续撞 batch_conflict/snapshot_complete。
    def test_intraday_conflict_or_rejected_resets_cycle_ids(self):
        for status, want in ((409, "conflict"), (422, "rejected")):
            col = self.collector()
            col._intraday_cycle = {"market": ("b_old", "s_old"),
                                   "sector": {"snapshot_id": "s_old2"}}
            with mock.patch.object(flow_proxy, "fetch_fflow_now", return_value=_FFLOW_OK), \
                    mock.patch.object(flow_proxy, "fetch_clist_now",
                                      return_value=_clist_payload([_sector_row()])), \
                    mock.patch.object(fc, "api_post",
                                      return_value=(status, {"error": "x"})):
                res = col.run_intraday(_TODAY)
            self.assertEqual(res, want)
            self.assertIsNone(col._intraday_cycle)
            self.assertEqual(col.state["pending_batches"], [])

    # 收盘 final 板块超限时必须按多批 seq 连续上传并在末批封口。
    def test_final_uploads_all_sharded_sector_batches(self):
        col = self.collector(datetime.datetime(2026, 12, 18, 15, 40, tzinfo=_TZ8))
        col.control = _ctrl_doc(stock_universe=["600000.SH"])
        col.cfg["stock_batch_target_bytes"] = 900
        rows = [_sector_row("BK%04d" % i, "板块名称%02d%s" % (i, "X" * 40))
                for i in range(1, 31)]
        posted = []

        def fake_post(cloud, path, token, env, timeout):
            posted.append(env)
            return 200, {"ok": True, "duplicate": False, "complete": True,
                         "snapshot_id": env["snapshot_id"], "seq": env.get("seq", 0),
                         "batch_id": env["batch_id"]}

        # 中文：sector 大表按字节目标拆成多批，seq/is_last 连续且共用同一 snapshot_id。
        with mock.patch.object(flow_proxy, "fetch_fflow_now", return_value=_FFLOW_OK), \
                mock.patch.object(flow_proxy, "fetch_clist_now",
                                  return_value=_clist_payload(rows, total=len(rows))), \
                mock.patch.object(fc, "api_post", side_effect=fake_post):
            res = col.run_final(_TODAY)
        self.assertEqual(res, "done")
        sector_batches = [e for e in posted if e.get("kind") == "sector"]
        self.assertGreater(len(sector_batches), 1)
        self.assertEqual([e["seq"] for e in sector_batches],
                         list(range(len(sector_batches))))
        self.assertEqual(sector_batches[-1]["is_last"], True)
        self.assertTrue(all(not e["is_last"] for e in sector_batches[:-1]))
        self.assertEqual({e["snapshot_id"] for e in sector_batches},
                         {sector_batches[0]["snapshot_id"]})
        self.assertEqual(col.state["last_result"]["stage"], "done")

    def test_stock_batches_split_progress_monotone_and_skip_bse(self):
        codes = ["%06d.SZ" % (i + 1) for i in range(60)]
        codes += ["430047.BJ", "920001.SZ"]
        col = self.collector(datetime.datetime(2026, 12, 18, 15, 40, tzinfo=_TZ8))
        col.control = _ctrl_doc(stock_universe=codes)
        col.cfg["stock_batch_target_bytes"] = 1200

        def fake_fetch(secid, klt, lmt):
            n = int(secid.split(".")[1])
            if n % 10 == 0:
                return _FFLOW_DOWN
            if n % 7 == 0:
                return _FFLOW_OLD
            return _FFLOW_OK

        # 构造 60 只候选（含北交所、昨收、缺数据、错误腿）验证动态切批。
        progress = {"codes_total": 0, "codes_no_data": 0, "codes_error": 0,
                    "skipped_bse": 0, "elapsed_sec": 0.0, "aborted_reason": ""}
        with mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=fake_fetch):
            batches = col.build_stock_batches(_TODAY, 0.0, progress)
        self.assertGreater(len(batches), 1)
        self.assertEqual(progress["skipped_bse"], 2)
        self.assertEqual(progress["codes_total"], 60)
        self.assertEqual(progress["codes_error"], 6)
        self.assertEqual(progress["codes_no_data"], 8)
        self.assertEqual([b["seq"] for b in batches], list(range(len(batches))))
        self.assertEqual([b["is_last"] for b in batches], [False] * (len(batches) - 1) + [True])
        self.assertEqual(len({b["batch_id"] for b in batches}), len(batches))
        self.assertEqual(len({b["snapshot_id"] for b in batches}), 1)
        all_rows = []
        prev = None
        for b in batches:
            self.assertLessEqual(fc.envelope_bytes(b), 1200)
            self.assertEqual(set(b), {"batch_id", "snapshot_id", "kind", "phase",
                                      "trade_date", "seq", "is_last", "payload", "progress"})
            self.assertEqual(set(b["progress"]), {"codes_total", "codes_no_data", "codes_error",
                                                  "skipped_bse", "elapsed_sec", "aborted_reason"})
            cur = b["progress"]
            if prev is not None:
                for k in ("codes_total", "codes_no_data", "codes_error", "skipped_bse"):
                    self.assertGreaterEqual(cur[k], prev[k])
                self.assertGreaterEqual(cur["elapsed_sec"], prev["elapsed_sec"])
            prev = cur
            for r in b["payload"]["rows"]:
                all_rows.append(r["ts_code"])
                self.assertEqual(set(r), {"ts_code", "trade_date", "main_net", "main_pct",
                                          "amount", "small_net", "medium_net", "large_net",
                                          "super_large_net"})
                self.assertEqual(r["trade_date"], _TODAY)
                self.assertTrue(r["ts_code"].endswith((".SH", ".SZ")))
                if r["main_pct"] is None:
                    self.assertIsNone(r["amount"])
                else:
                    self.assertIsNotNone(r["amount"])
                    self.assertGreaterEqual(r["amount"], 0.0)
        self.assertEqual(len(all_rows), len(set(all_rows)))
        self.assertEqual(len(all_rows), progress["codes_total"] - progress["codes_error"] - progress["codes_no_data"])

    # 连续拉取错误达到阈值后以 aborted_reason 收尾。
    def test_stock_batches_consecutive_errors_abort(self):
        codes = ["00000%d.SZ" % i for i in range(1, 8)]
        col = self.collector(datetime.datetime(2026, 12, 18, 15, 40, tzinfo=_TZ8))
        col.control = _ctrl_doc(stock_universe=codes)
        col.cfg["consecutive_fetch_error_abort"] = 3
        progress = {"codes_total": 0, "codes_no_data": 0, "codes_error": 0,
                    "skipped_bse": 0, "elapsed_sec": 0.0, "aborted_reason": ""}
        with mock.patch.object(flow_proxy, "fetch_fflow_now", return_value=_FFLOW_DOWN):
            batches = col.build_stock_batches(_TODAY, 0.0, progress)
        self.assertEqual(progress["aborted_reason"], "upstream_unavailable")
        self.assertEqual(progress["codes_error"], 3)
        self.assertEqual(len(batches), 1)
        self.assertTrue(batches[0]["is_last"])
        self.assertEqual(batches[0]["payload"]["rows"], [])
        self.assertEqual(batches[0]["progress"]["aborted_reason"], "upstream_unavailable")
        self.assertLessEqual(batches[0]["progress"]["codes_error"], batches[0]["progress"]["codes_total"])

    def test_stock_batches_deadline_1630_stops_fetch_and_closes(self):
        col = self.collector(datetime.datetime(2026, 12, 18, 16, 30, tzinfo=_TZ8))
        col.control = _ctrl_doc(stock_universe=["600000.SH", "000001.SZ"])
        progress = {"codes_total": 0, "codes_no_data": 0, "codes_error": 0,
                    "skipped_bse": 0, "elapsed_sec": 0.0, "aborted_reason": ""}
        with mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=AssertionError("no fetch")):
            batches = col.build_stock_batches(_TODAY, 0.0, progress)
        self.assertEqual(progress["aborted_reason"], "window_deadline")
        self.assertEqual(len(batches), 1)
        self.assertTrue(batches[0]["is_last"])
        self.assertEqual(batches[0]["progress"]["codes_total"], 2)


class TestUploadRetryAndStop(_Base):
    def _env(self, bid="b_retry", seq=0, last=True):
        return {"batch_id": bid, "snapshot_id": "s_retry", "kind": "market",
                "phase": "intraday", "trade_date": _TODAY, "seq": seq, "is_last": last,
                "payload": {"flow": {"date": _TODAY, "main_net": 1.0, "main_pct": None,
                                     "small_net": 0.0, "medium_net": 0.0,
                                     "large_net": 0.0, "super_large_net": 0.0}}}

    def test_retry_reuses_identical_bytes_and_batch_id(self):
        col = self.collector()
        env = self._env()
        raw_seen = []

        def fake_post(cloud, path, token, body_env, timeout):
            raw_seen.append(fc.canonical_json(body_env))
            if len(raw_seen) == 1:
                return 503, {"error": "storage_error"}
            return 200, {"ok": True, "duplicate": True, "complete": True,
                         "snapshot_id": env["snapshot_id"], "seq": 0, "batch_id": env["batch_id"]}

        with mock.patch.object(fc, "api_post", side_effect=fake_post), \
                mock.patch.object(fc.time, "sleep") as sl, \
                mock.patch.object(fc.time, "time", side_effect=[0.0, 2.0, 5.0, 10.0, 20.0, 40.0]):
            res = col._upload_batch(env)
        self.assertEqual(res, "ok")
        self.assertEqual(len(raw_seen), 2)
        self.assertEqual(raw_seen[0], raw_seen[1])
        self.assertTrue(sl.called)

    def test_retry_budget_exhausted_defers_and_keeps_pending(self):
        col = self.collector()
        col.cfg["upload_retry_budget_sec"] = 0.0
        env = self._env(bid="b_defer")
        col._enqueue([env])
        with mock.patch.object(fc, "api_post", return_value=(502, {"error": "bad_gateway"})):
            res = col._flush_pending()
        self.assertEqual(res, "defer")
        with open(self.state_path(), encoding="utf-8") as fh:
            st = json.load(fh)
        self.assertEqual([b["batch_id"] for b in st["pending_batches"]], ["b_defer"])

    def test_409_clears_pending_aborts_round(self):
        col = self.collector()
        env = self._env(bid="b_conflict")
        col._enqueue([env])
        with mock.patch.object(fc, "api_post", return_value=(409, {"error": "batch_conflict"})) as post:
            res = col._flush_pending()
        self.assertEqual(res, "conflict")
        self.assertEqual(post.call_count, 1)
        self.assertEqual(col.state["pending_batches"], [])

    def test_401_and_403_clear_pending_and_stop(self):
        for code, want in ((401, "unauthorized"), (403, "disabled")):
            col = self.collector()
            col._enqueue([self._env(bid="b_%d" % code)])
            with mock.patch.object(fc, "api_post", return_value=(code, {"error": "x"})), \
                    mock.patch.object(fc, "canonical_json", wraps=fc.canonical_json):
                res = col._flush_pending()
            self.assertEqual(res, want)
            self.assertEqual(col.state["pending_batches"], [])
            self.assertEqual(col.stop_reason, want)

    def test_duplicate_200_marks_sent_idempotently(self):
        col = self.collector()
        env = self._env(bid="b_dup")
        col._enqueue([env])
        resp = {"ok": True, "duplicate": True, "complete": False,
                "snapshot_id": "s_retry", "seq": 0, "batch_id": "b_dup"}
        with mock.patch.object(fc, "api_post", return_value=(200, resp)):
            self.assertEqual(col._flush_pending(), "ok")
        self.assertEqual(col.state["pending_batches"], [])
        self.assertIn("b_dup", col.state["sent_batch_ids"])


class TestSectorAndDryRun(_Base):
    def _trading_patches(self, posted):
        market = _FFLOW_OK
        sectors = _clist_payload([_sector_row()])

        def fake_get(cloud, path, token, timeout):
            return _ctrl_doc()

        def fake_post(cloud, path, token, env, timeout):
            posted.append((path, fc.canonical_json(env)))
            return 200, {"ok": True, "duplicate": False, "complete": True,
                         "snapshot_id": env["snapshot_id"], "seq": env.get("seq", 0),
                         "batch_id": env["batch_id"]}

        return (mock.patch.object(fc, "api_get", side_effect=fake_get),
                mock.patch.object(fc, "api_post", side_effect=fake_post),
                mock.patch.object(flow_proxy, "fetch_fflow_now", return_value=market),
                mock.patch.object(flow_proxy, "fetch_clist_now", return_value=sectors))

    # 单轮交易时段依次上传 market 与 sector 快照。
    def test_once_session_uploads_market_and_sector_round(self):
        col = self.collector()
        posted = []
        p1, p2, p3, p4 = self._trading_patches(posted)
        with p1, p2, p3, p4:
            rc, out = self.run_capture(col)
        self.assertEqual(rc, 0)
        self.assertEqual([json.loads(raw)["kind"] for _, raw in posted], ["market", "sector"])
        every = [json.loads(raw) for _, raw in posted]
        for env in every:
            self.assertEqual(env["phase"], "intraday")
            self.assertEqual(env["trade_date"], _TODAY)
            self.assertNotIn("progress", env)
            self.assertEqual(env["seq"], 0)
            self.assertTrue(env["is_last"])
        for path, _ in posted:
            self.assertEqual(path, fc.FLOW_INGEST_PATH)
        with open(self.state_path(), encoding="utf-8") as fh:
            st = json.load(fh)
        self.assertEqual(st.get("last_control_revision"), 1)
        self.assertEqual(st.get("enabled_cache"), True)
        self.assertEqual(st.get("pending_batches"), [])
        self.assertFalse(os.path.exists(os.path.join(self.state_dir, "flow_collector.lock")))

    def test_final_retry_flushes_pending_without_second_final_snapshot(self):
        col = self.collector(datetime.datetime(2026, 12, 18, 15, 40, tzinfo=_TZ8))
        col.cfg["upload_retry_budget_sec"] = 0.0
        col.control = _ctrl_doc(stock_universe=["600000.SH"])
        fetch_counts = {"market": 0, "stock": 0}
        posts = {"market_ok": 0, "sector_fail": 0, "sector_ok": 0}

        def fake_fflow(secid, klt, lmt):
            if secid == "1.000001":
                fetch_counts["market"] += 1
            else:
                fetch_counts["stock"] += 1
            return _FFLOW_OK

        def fake_clist(fs, fields, pn, pz):
            return _clist_payload([_sector_row()])

        def fake_post(cloud, path, token, env, timeout):
            kind = env.get("kind")
            if kind == "sector" and posts["sector_ok"] == 0 and posts["sector_fail"] == 0:
                posts["sector_fail"] += 1
                return 503, {"error": "storage_error"}
            if kind == "market":
                posts["market_ok"] += 1
            elif kind == "sector":
                posts["sector_ok"] += 1
            return 200, {"ok": True, "duplicate": False, "complete": True,
                         "snapshot_id": env["snapshot_id"], "seq": env.get("seq", 0),
                         "batch_id": env["batch_id"]}

        with mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=fake_fflow), \
                mock.patch.object(flow_proxy, "fetch_clist_now", side_effect=fake_clist), \
                mock.patch.object(fc, "api_post", side_effect=fake_post), \
                mock.patch.object(fc.time, "sleep"):
            first = col.run_final(_TODAY)
        self.assertEqual(first, "defer")
        self.assertEqual(col.state["last_result"]["stage"], "final_market_ok")
        self.assertEqual([b["kind"] for b in col.state["pending_batches"]], ["sector"])
        self.assertEqual(col.state["pending_batches"][0]["phase"], "final")

        with mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=fake_fflow), \
                mock.patch.object(flow_proxy, "fetch_clist_now", side_effect=fake_clist), \
                mock.patch.object(fc, "api_post", side_effect=fake_post), \
                mock.patch.object(fc.time, "sleep"):
            second = col.run_final(_TODAY)
        self.assertEqual(second, "done")
        self.assertEqual(fetch_counts["market"], 1)
        self.assertEqual(posts["market_ok"], 1)
        self.assertEqual(posts["sector_fail"], 1)
        self.assertEqual(posts["sector_ok"], 1)
        self.assertEqual(fetch_counts["stock"], 1)
        self.assertEqual(col.state["pending_batches"], [])
        self.assertEqual(col.state["last_result"]["stage"], "done")

    def test_dry_run_never_posts_or_writes_state(self):
        col = self.collector(datetime.datetime(2026, 12, 18, 8, 0, tzinfo=_TZ8), dry_run=True)
        with mock.patch.object(fc, "api_get", return_value=_ctrl_doc()), \
                mock.patch.object(fc, "api_post", side_effect=AssertionError("post")), \
                mock.patch.object(flow_proxy, "fetch_fflow_now", return_value=_FFLOW_OK), \
                mock.patch.object(flow_proxy, "fetch_clist_now", return_value=_clist_payload([_sector_row()])):
            rc, out = self.run_capture(col)
        self.assertEqual(rc, 0)
        self.assertIn("FLOW_COLLECTOR_DRYRUN kind=market rows=1 batch_bytes=", out)
        self.assertIn("FLOW_COLLECTOR_DRYRUN kind=sector rows=1 batch_bytes=", out)
        self.assertFalse(os.path.exists(self.state_path()))
        self.assertFalse(os.path.exists(os.path.join(self.state_dir, "flow_collector.lock")))


class TestDynamicClock(_Base):
    def test_live_clock_read_every_tick_and_main_uses_now_fn(self):
        times = [datetime.datetime(2026, 12, 18, 9, 25, tzinfo=_TZ8),
                 datetime.datetime(2026, 12, 18, 9, 26, tzinfo=_TZ8)]
        with mock.patch.object(fc, "bj_now", side_effect=times):
            col = fc.Collector(self.cfg, "tok", self.args(once=False), None)
            self.assertIsNone(col.now)
            self.assertEqual(col._now(), times[0])
            self.assertEqual(col._now(), times[1])
        src = open(fc.__file__, encoding="utf-8").read()
        self.assertIn("Collector(cfg, token, args, None, now_fn=bj_now)", src)

    def test_loop_exits_when_live_clock_leaves_window(self):
        state = {"t": datetime.datetime(2026, 12, 18, 10, 0, tzinfo=_TZ8)}

        def adv():
            return state["t"]

        def sleep_and_advance(_sec):
            state["t"] = datetime.datetime(2026, 12, 18, 12, 0, tzinfo=_TZ8)

        col = self.collector(cfg=self.cfg, once=False)
        col.now = None
        col.now_fn = adv
        col.cfg["run_windows"] = ["09:25-11:35"]
        col._sleep = sleep_and_advance
        with mock.patch.object(fc, "api_get", return_value=_ctrl_doc(enabled=False)), \
                mock.patch.object(flow_proxy, "fetch_fflow_now", side_effect=AssertionError("net")), \
                mock.patch.object(fc, "api_post", side_effect=AssertionError("post")):
            rc, out = self.run_capture(col)
        self.assertEqual(rc, 0)
        self.assertIn("window=outside exit", out)
        self.assertFalse(os.path.exists(col.lock_path))


class TestCliAndConfig(_Base):
    def test_cli_rejects_token_argument(self):
        cfg_path = os.path.join(self.tmp, "flow_collector.json")
        with open(cfg_path, "w", encoding="utf-8") as fh:
            json.dump(self.cfg, fh)
        for flag in ("--token", "--token=leak"):
            with self.assertRaises(SystemExit) as cm:
                fc.main(["--config", cfg_path, flag, "value"])
            self.assertNotEqual(cm.exception.code, 0)

    # 配置校验：HTTPS、无凭证、body 上限与正数定时器。
    def test_load_config_requires_https_and_valid_range(self):
        good = dict(self.cfg)
        path = os.path.join(self.tmp, "cfg.json")
        with open(path, "w", encoding="utf-8") as fh:
            json.dump(good, fh)
        loaded = fc.load_config(path)
        self.assertEqual(loaded["max_body_bytes"], 49152)
        for bad_update in ({"cloud_url": "http://cloud.example.test"},
                           {"cloud_url": "https://user:pass@cloud.example.test"},
                           {"max_body_bytes": 1024},
                           {"run_windows": ["bad"]},
                           {"intraday_interval_sec": 0}):
            bad = dict(good)
            bad.update(bad_update)
            with open(path, "w", encoding="utf-8") as fh:
                json.dump(bad, fh)
            with self.assertRaises(ValueError, msg=str(bad_update)):
                fc.load_config(path)

    # 入口日志不泄露 token；dry-run 零 POST 且沿用控制面检查。
    def test_main_logs_no_token_and_dry_run_flow(self):
        cfg_path = os.path.join(self.tmp, "flow_collector.json")
        token = "fcol_fc_super_secret.abc123SECRET"
        with open(cfg_path, "w", encoding="utf-8") as fh:
            json.dump(self.cfg, fh)
        with open(self.cfg["token_file"], "w", encoding="utf-8") as fh:
            fh.write(token + "\n")
        with mock.patch.object(fc, "bj_now", return_value=_NOW_SESSION), \
                mock.patch.object(fc, "api_get", return_value=_ctrl_doc(enabled=False)), \
                mock.patch.object(fc, "api_post", side_effect=AssertionError("post")):
            buf = io.StringIO()
            with redirect_stdout(buf):
                rc = fc.main(["--config", cfg_path, "--once"])
        out = buf.getvalue()
        self.assertEqual(rc, 0)
        self.assertIn("token_present=1 control_host=cloud.example.test", out)
        self.assertNotIn(token, out)
        self.assertNotIn("abc123SECRET", out)


class TestNoCacheFetchers(unittest.TestCase):
    def setUp(self):
        flow_proxy.clear_cache()

    def test_fetch_fflow_now_failure_then_success_not_cached(self):
        body = '{"rc":0,"data":{"klines":["2026-12-18,1,2,3,4,5,6"]}}'
        seq = [(502, ""), (200, body)]
        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=seq) as up:
            first = flow_proxy.fetch_fflow_now("1.000001", 1, 0)
            second = flow_proxy.fetch_fflow_now("1.000001", 1, 0)
        self.assertFalse(first["ok"])
        self.assertTrue(second["ok"])
        self.assertEqual(up.call_count, 2)
        self.assertEqual(flow_proxy._cache, {})

    def test_fetch_clist_now_failure_then_success_not_cached(self):
        # 失败不缓存：首轮 primary 502 且替代上游也失败 ⇒ ok=False；
        # 次轮 primary 200 ⇒ ok=True。替代上游失败需单独桩，避免它替 primary 消耗 mock 序列。
        body = '{"rc":0,"data":{"total":0,"diff":[]}}'
        seq = [(502, ""), (200, body)]
        with mock.patch.object(flow_proxy, "_clist_primary_cooling", return_value=False), \
             mock.patch.object(flow_proxy, "_clist_fallback_body",
                               side_effect=RuntimeError("fallback_down")), \
             mock.patch.object(flow_proxy, "fetch_upstream", side_effect=seq) as up:
            first = flow_proxy.fetch_clist_now("m:90+t:2", "f12,f14", 1, 100)
            second = flow_proxy.fetch_clist_now("m:90+t:2", "f12,f14", 1, 100)
        self.assertFalse(first["ok"])
        self.assertTrue(second["ok"])
        self.assertEqual(up.call_count, 2)
        self.assertEqual(flow_proxy._cache, {})


if __name__ == "__main__":
    unittest.main()
