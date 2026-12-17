# test_legacy_position_transition_20261217.py — §LEGACY-POSITION-TRANSITION 行为锁。
#
# 用户口径（2026-12-17）：老持仓老办法、新持仓新办法；不整体关闭 §359/§360。
# 本文件同时锁两半：
#   1. 云端绑定状态（bootstrap / 严格校验 / flock / fills 重放 / misses / 冻结 / 退役）；
#   2. 规则层与策略层消费（legacy_position_codes 只跳新增止盈回吐/锁利与止损自适应，
#      收盘预算与回补闸对所有仓生效；静态 base 不得出现该运行态键）。
import contextlib
import importlib.util
import io
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
GATEWAY = os.path.dirname(HERE)
REPO = os.path.dirname(GATEWAY)
sys.path.insert(0, GATEWAY)

import local_executor as lex  # noqa: E402
import qmt_internal_strategy as strat  # noqa: E402

HR_PATH = os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py")
_spec = importlib.util.spec_from_file_location("hotreload_legacy_test", HR_PATH)
hr = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(hr)

ADMIN = "u_1785377969825355000"
FACAI = "u_1788408282454044500"
DAY = "20261217"


def _db(path, positions=(), fills=(), with_fills=True):
    conn = sqlite3.connect(path)
    conn.execute("CREATE TABLE real_positions (user_id TEXT, ts_code TEXT, qty REAL)")
    if with_fills:
        conn.execute("CREATE TABLE fills (id INTEGER PRIMARY KEY AUTOINCREMENT,"
                     " user_id TEXT, code TEXT, side TEXT, qty REAL, traded_at TEXT)")
    for uid, code, qty in positions:
        conn.execute("INSERT INTO real_positions VALUES (?,?,?)", (uid, code, qty))
    for uid, code, side, qty, at in fills:
        conn.execute("INSERT INTO fills (user_id, code, side, qty, traded_at)"
                     " VALUES (?,?,?,?,?)", (uid, code, side, qty, at))
    conn.commit()
    conn.close()


def _ctx(**overrides):
    base = {
        "symbol": "301600.SZ", "day": DAY, "weekday": 4, "closed_days": [],
        "hhmm": "10:30", "trading_day": True,
        "last_price": 82.68, "prev_close": 84.0, "volume_ratio": 1.0,
        "position_qty": 2600, "position_cost": 76.85, "tp_plan_cost": 76.85,
        "tp_known": True, "tp_pct": None, "tp_peak": 84.99,
        "tp_stage": 0, "tp_manual": False, "tp_dragon_open_no_reseal": False,
    }
    base.update(overrides)
    return base


def _healthy_sl_ctx(**overrides):
    base = {
        "symbol": "301600.SZ", "day": DAY, "trading_day": True,
        "hhmm": "09:33", "last_price": 9.25, "prev_close": 10.0,
        "volume_ratio": 1.0, "flow_today_pct": 0.0,
        "position_qty": 1000, "position_cost": 10.0,
        "bars_closed": [{"high": 10.2, "low": 9.8, "close": 10.0}] * 6,
    }
    base.update(overrides)
    return base


class LegacyRuleLayerTest(unittest.TestCase):
    def setUp(self):
        self.p = dict(lex.PARAMS)

    def test_legacy_position_matches_normalized_code(self):
        for sym in ("301600.SZ", "301600.sz", "301600"):
            self.assertTrue(lex._legacy_position(
                dict(self.p, legacy_position_codes=["301600"]),
                {"symbol": sym}), sym)
        self.assertFalse(lex._legacy_position(
            dict(self.p, legacy_position_codes=["301600"]),
            {"symbol": "600000.SH"}))
        self.assertFalse(lex._legacy_position(
            dict(self.p, legacy_position_codes=["301600"]), {}))
        self.assertFalse(lex._legacy_position(
            dict(self.p, legacy_position_codes=["301600"]), {"symbol": ""}))

    def test_missing_or_empty_legacy_codes_means_new_rules(self):
        for codes in (None, [], "301600", 301600):
            p = dict(self.p)
            p.pop("legacy_position_codes", None)
            if codes is not None:
                p["legacy_position_codes"] = codes
            self.assertFalse(lex._legacy_position(p, {"symbol": "301600.SZ"}))

    def test_legacy_position_does_not_cross_account(self):
        p = dict(self.p, legacy_position_codes=["600903"])
        self.assertFalse(lex._legacy_position(p, {"symbol": "301600.SZ"}))
        p = dict(self.p, legacy_position_codes=["301600"])
        self.assertTrue(lex._legacy_position(p, {"symbol": "301600.SZ"}))

    def test_tp_new_golden_and_legacy_skip(self):
        golden = dict(position_qty=2600, position_cost=76.85,
                      tp_plan_cost=76.85, tp_peak=84.99, tp_pct=None,
                      tp_stage=0, tp_manual=False, symbol="301600.SZ")
        hit = lex.rule_take_profit(self.p, _ctx(last_price=82.68, **golden))
        self.assertIsNotNone(hit)
        self.assertEqual(hit["qty"], 1300)
        old = dict(self.p, legacy_position_codes=["301600"])
        self.assertIsNone(lex.rule_take_profit(
            old, _ctx(last_price=82.68, **golden)))
        # Old 4% line (~81.59) still fires on its own.
        self.assertIsNotNone(lex.rule_take_profit(
            old, _ctx(last_price=81.50, **golden)))
        self.assertIsNotNone(lex.rule_take_profit(
            old, _ctx(last_price=80.78, **golden)))

    def test_tp_legacy_clear_skips_new_lock_but_keeps_old_clear(self):
        base = dict(position_qty=1000, position_cost=10.0, tp_plan_cost=10.0,
                    tp_peak=10.4, tp_pct=None, tp_stage=1, tp_manual=False,
                    symbol="301600.SZ")
        new_hit = lex.rule_take_profit_clear(
            self.p, _ctx(last_price=10.14, **base))
        self.assertIsNotNone(new_hit)
        old = dict(self.p, legacy_position_codes=["301600"])
        self.assertIsNone(lex.rule_take_profit_clear(
            old, _ctx(last_price=10.14, **base)))
        # Old clear_retr (7%) still owns the leg.
        old_clear = dict(base, tp_peak=10.6)
        self.assertIsNotNone(lex.rule_take_profit_clear(
            old, _ctx(last_price=9.80, **old_clear)))

    def test_sl_legacy_uses_old_shifted_lines_and_no_probe_guard(self):
        p_old = dict(self.p, legacy_position_codes=["301600"])
        c_old = _healthy_sl_ctx()
        base = lex._shifted_lines(p_old, c_old)
        lines = lex._stop_loss_lines(p_old, c_old)
        self.assertAlmostEqual(lines["sl_ratio"], base["sl_ratio"])
        self.assertAlmostEqual(lines["reduce_ratio"], base["reduce_ratio"])
        self.assertEqual(lines["buffer_pp"], 0)
        self.assertEqual(lines["loss_pp"], 0)
        self.assertFalse(lines["stress"])
        self.assertEqual(lines["known"], 0)
        self.assertFalse(lex._stop_probe_guard(p_old, c_old, lines, 10.0, 9.25))
        # -7.5% fires the legacy clear; the widened -8.5% new line would not.
        self.assertIsNotNone(lex.rule_stop_loss(
            p_old, _healthy_sl_ctx(last_price=9.25)))
        self.assertIsNone(lex.rule_stop_loss(
            self.p, _healthy_sl_ctx(last_price=9.25)))
        # -4.5% trims under legacy; the widened -5.5% new line would not.
        self.assertIsNotNone(lex.rule_reduce_position(
            p_old, _healthy_sl_ctx(last_price=9.55)))
        self.assertIsNone(lex.rule_reduce_position(
            self.p, _healthy_sl_ctx(last_price=9.55)))

    def test_sl_new_rules_unaffected_control(self):
        lines = lex._stop_loss_lines(self.p, _healthy_sl_ctx())
        self.assertAlmostEqual(lines["buffer_pp"], 1.5)
        self.assertAlmostEqual(lines["sl_ratio"], 0.915)
        self.assertAlmostEqual(lines["reduce_ratio"], 0.945)

    def test_confirm_sell_close_budget_applies_to_legacy(self):
        # 收盘确认窗预算对所有仓生效：老仓在 14:48 首次命中也要立即放行，
        # 不因 legacy_position_codes 绑定而被豁免出收盘保护。
        old_params = strat.PARAMS
        old_state = dict(strat._STATE)
        try:
            strat.PARAMS = {
                "sell_confirm_window_min": 15,
                "sell_confirm_window_cap_min": 30,
                "sell_confirm_rebound_pct": 0.7,
                "sell_confirm_close_reserve_min": 5,
                "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
                "legacy_position_codes": ["301600"],
            }
            strat._STATE.update({"sell_obs": {}, "sell_obs_day": "", "warned": {}})
            now = datetime(2026, 12, 17, 14, 48, 0,
                           tzinfo=timezone(timedelta(hours=8))).timestamp()
            self.assertTrue(strat._confirm_sell(
                DAY, "301600.SZ", "take_profit", now, 82.0))
        finally:
            strat.PARAMS = old_params
            strat._STATE.clear()
            strat._STATE.update(old_state)

    def test_no_prefill_or_cross_day_inherit(self):
        self.assertNotIn("tp_fired", strat._STATE)
        self.assertIsInstance(strat._STATE.get("stop_fired"), set)
        self.assertEqual(strat._STATE.get("stop_fired"), set())
        # A legacy list alone never fills trigger state.
        self.assertFalse(lex._legacy_position(
            dict(self.p, legacy_position_codes=["301600"]), {"symbol": "600000.SH"}))


class LegacyBindingsCloudTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        self.db = os.path.join(self.dir, "live.db")
        self.state = os.path.join(self.dir, "legacy_position_bindings.json")
        self.lock = os.path.join(self.dir, "legacy_position_bindings.lock")
        self.keep = (hr.DATA_DIR, hr.LIVE_DB, hr.LEGACY_BINDINGS_PATH,
                     hr.LEGACY_BINDINGS_LOCK)
        hr.DATA_DIR = self.dir
        hr.LIVE_DB = self.db
        hr.LEGACY_BINDINGS_PATH = self.state
        hr.LEGACY_BINDINGS_LOCK = self.lock

    def tearDown(self):
        (hr.DATA_DIR, hr.LIVE_DB, hr.LEGACY_BINDINGS_PATH,
         hr.LEGACY_BINDINGS_LOCK) = self.keep

    def _read_state(self):
        with open(self.state, encoding="utf-8") as fh:
            return json.load(fh)

    def _created(self):
        return self._read_state()["bindings"][0]["created_at"]

    def _at(self, base, minutes):
        return (datetime.strptime(base, "%Y-%m-%d %H:%M:%S")
                + timedelta(minutes=minutes)).strftime("%Y-%m-%d %H:%M:%S")

    def _bootstrap_both(self):
        _db(self.db, positions=[
            (ADMIN, "301600.SZ", 1000), (ADMIN, "000001.SZ", 0),
            (FACAI, "600903.SH", 500), ("u_other", "600000.SH", 100),
        ])
        self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), ["301600"])
        return self._read_state()

    def test_bootstrap_binds_only_both_accounts_positive_qty(self):
        state = self._bootstrap_both()
        self.assertEqual(state["version"], 1)
        self.assertEqual(state["created_day"], DAY)
        got = sorted((b["user_id"], b["code"], b["base_qty"], b["misses"])
                     for b in state["bindings"])
        self.assertEqual(got, [(ADMIN, "301600", 1000.0, 0),
                               (FACAI, "600903", 500.0, 0)])
        self.assertTrue(all(b["created_at"] for b in state["bindings"]))
        self.assertEqual(hr.update_legacy_bindings(FACAI, DAY), ["600903"])

    def test_bootstrap_does_not_run_second_db_read(self):
        _db(self.db, positions=[(ADMIN, "301600.SZ", 1000)])
        orig = hr._legacy_read_db
        hr._legacy_read_db = lambda uid: (_ for _ in ()).throw(
            AssertionError("bootstrap must return before the miss/replay read"))
        try:
            self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), ["301600"])
        finally:
            hr._legacy_read_db = orig

    def test_bootstrap_failure_aborts_and_writes_nothing(self):
        hr.LIVE_DB = os.path.join(self.dir, "missing.db")
        with self.assertRaises(hr.LegacyBindingsError) as cm:
            hr.update_legacy_bindings(ADMIN, DAY)
        self.assertEqual(cm.exception.reason, "legacy_bindings_bootstrap_fail")
        self.assertFalse(os.path.exists(self.state))

    def test_db_failure_freezes_bindings(self):
        self._bootstrap_both()
        before = open(self.state, "rb").read()
        hr.LIVE_DB = os.path.join(self.dir, "missing.db")
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            got = hr.update_legacy_bindings(ADMIN, DAY)
        self.assertEqual(got, ["301600"])
        self.assertEqual(open(self.state, "rb").read(), before)
        self.assertIn("LEGACY_BINDINGS_DB_FREEZE", buf.getvalue())

    def test_single_empty_read_does_not_retire(self):
        # 安全边界：单次空快照（数据库读回 0 行）不得判定清仓，必须连续
        # LEGACY_MISS_CONFIRM 次缺失才进入退役流程。
        self._bootstrap_both()
        conn = sqlite3.connect(self.db)
        conn.execute("DELETE FROM real_positions WHERE user_id=?", (ADMIN,))
        conn.commit()
        conn.close()
        self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), ["301600"])
        state = self._read_state()
        b = [x for x in state["bindings"] if x["user_id"] == ADMIN][0]
        self.assertEqual(b["misses"], 1)
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO real_positions VALUES (?,?,?)",
                     (ADMIN, "301600.SZ", 1000))
        conn.commit()
        conn.close()
        self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), ["301600"])
        state = self._read_state()
        b = [x for x in state["bindings"] if x["user_id"] == ADMIN][0]
        self.assertEqual(b["misses"], 0)

    def test_two_consecutive_misses_retire_only_this_account(self):
        self._bootstrap_both()
        conn = sqlite3.connect(self.db)
        conn.execute("DELETE FROM real_positions WHERE user_id=?", (ADMIN,))
        conn.commit()
        conn.close()
        self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), ["301600"])
        self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), [])
        state = self._read_state()
        self.assertFalse([x for x in state["bindings"] if x["user_id"] == ADMIN])
        self.assertTrue([x for x in state["bindings"] if x["user_id"] == FACAI])
        self.assertEqual(state["retired"][-1],
                         {"user_id": ADMIN, "code": "301600", "retired_day": DAY})
        self.assertEqual(hr.update_legacy_bindings(FACAI, DAY), ["600903"])

    def test_all_retired_is_terminal_and_logs(self):
        # 两账号全部绑定清仓后进入终态：状态文件保留 retired 记录、日志
        # 打印终态标记，后续调用不再重复写状态或误恢复旧绑定。
        self._bootstrap_both()
        conn = sqlite3.connect(self.db)
        conn.execute("DELETE FROM real_positions")
        conn.commit()
        conn.close()
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            for _ in range(2):
                hr.update_legacy_bindings(ADMIN, DAY)
            for _ in range(2):
                hr.update_legacy_bindings(FACAI, DAY)
        state = self._read_state()
        self.assertEqual(state["bindings"], [])
        self.assertEqual(state["all_retired_day"], DAY)
        self.assertTrue(os.path.exists(self.state))
        self.assertIn("LEGACY_BINDINGS_RETIRED", buf.getvalue())
        # A new position after the terminal state never re-bootstraps.
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO real_positions VALUES (?,?,?)",
                     (ADMIN, "301600.SZ", 1000))
        conn.commit()
        conn.close()
        self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), [])

    def test_other_account_gets_empty_list(self):
        _db(self.db, positions=[(ADMIN, "301600.SZ", 1000)])
        self.assertEqual(hr.update_legacy_bindings("u_other", DAY), [])
        self.assertFalse(os.path.exists(self.state))

    def test_corrupt_state_raises_not_resets(self):
        # 状态文件损坏/版本不符必须抛 LegacyBindingsError 中止本轮烘焙，
        # 绝不允许静默重置绑定（否则老仓会被误当新仓走新规）。
        _db(self.db, positions=[(ADMIN, "301600.SZ", 1000)])
        cases = [
            "{not json",
            json.dumps({"version": 2}),
            json.dumps({"version": 1, "created_day": DAY, "bindings": [
                {"user_id": ADMIN, "code": "301600", "misses": 0,
                 "base_qty": 1000}], "retired": [], "all_retired_day": ""}),
            json.dumps({"version": 1, "created_day": DAY, "bindings": [],
                        "retired": [], "all_retired_day": ""}),
        ]
        for text in cases:
            with open(self.state, "w", encoding="utf-8") as fh:
                fh.write(text)
            before = open(self.state, "rb").read()
            with self.assertRaises(hr.LegacyBindingsError) as cm:
                hr.update_legacy_bindings(ADMIN, DAY)
            self.assertEqual(cm.exception.reason, "legacy_bindings_corrupt")
            self.assertEqual(open(self.state, "rb").read(), before)

    def test_cross_account_new_position_not_bound(self):
        self._bootstrap_both()
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO real_positions VALUES (?,?,?)",
                     (FACAI, "301600.SZ", 800))
        conn.commit()
        conn.close()
        self.assertEqual(hr.update_legacy_bindings(FACAI, DAY), ["600903"])
        state = self._read_state()
        self.assertFalse([x for x in state["bindings"]
                          if x["user_id"] == FACAI and x["code"] == "301600"])

    def test_reopen_after_clear_retires_immediately(self):
        self._bootstrap_both()
        created = self._created()
        conn = sqlite3.connect(self.db)
        conn.execute("UPDATE real_positions SET qty=500 WHERE user_id=? AND ts_code=?",
                     (ADMIN, "301600.SZ"))
        conn.execute("INSERT INTO fills (user_id, code, side, qty, traded_at)"
                     " VALUES (?,?,?,?,?)",
                     (ADMIN, "301600", "卖出", 1000, self._at(created, 1)))
        conn.execute("INSERT INTO fills (user_id, code, side, qty, traded_at)"
                     " VALUES (?,?,?,?,?)",
                     (ADMIN, "301600", "买入", 500, self._at(created, 2)))
        conn.commit()
        conn.close()
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            got = hr.update_legacy_bindings(ADMIN, DAY)
        self.assertEqual(got, [])
        state = self._read_state()
        self.assertFalse([x for x in state["bindings"] if x["user_id"] == ADMIN])
        self.assertEqual(state["retired"][-1],
                         {"user_id": ADMIN, "code": "301600", "retired_day": DAY})
        self.assertIn("reason=reopened", buf.getvalue())

    def test_add_or_reduce_keeps_binding(self):
        self._bootstrap_both()
        created = self._created()
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO fills (user_id, code, side, qty, traded_at)"
                     " VALUES (?,?,?,?,?)",
                     (ADMIN, "301600", "买入", 200, self._at(created, 1)))
        conn.commit()
        conn.close()
        self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), ["301600"])
        state = self._read_state()
        b = [x for x in state["bindings"] if x["user_id"] == ADMIN][0]
        self.assertEqual(b["base_qty"], 1000.0)
        self.assertEqual(b["misses"], 0)
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO fills (user_id, code, side, qty, traded_at)"
                     " VALUES (?,?,?,?,?)",
                     (ADMIN, "301600", "卖出", 300, self._at(created, 2)))
        conn.commit()
        conn.close()
        self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), ["301600"])

    def test_snapshot_only_add_not_retired(self):
        self._bootstrap_both()
        created = self._created()
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO fills (user_id, code, side, qty, traded_at)"
                     " VALUES (?,?,?,?,?)",
                     (ADMIN, "301600", "买入", 200, self._at(created, 1)))
        conn.commit()
        conn.close()
        self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), ["301600"])

    def test_time_only_fill_is_ignored(self):
        self.assertEqual(hr._legacy_ts_norm("20:00:00"), "")
        self._bootstrap_both()
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO fills (user_id, code, side, qty, traded_at)"
                     " VALUES (?,?,?,?,?)",
                     (ADMIN, "301600", "卖出", 1000, "20:00:00"))
        conn.execute("INSERT INTO fills (user_id, code, side, qty, traded_at)"
                     " VALUES (?,?,?,?,?)",
                     (ADMIN, "301600", "买入", 500, "20:00:01"))
        conn.commit()
        conn.close()
        self.assertEqual(hr.update_legacy_bindings(ADMIN, DAY), ["301600"])

    def test_fills_read_failure_freezes(self):
        self._bootstrap_both()
        before = open(self.state, "rb").read()
        conn = sqlite3.connect(self.db)
        conn.execute("DROP TABLE fills")
        conn.commit()
        conn.close()
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            got = hr.update_legacy_bindings(ADMIN, DAY)
        self.assertEqual(got, ["301600"])
        self.assertEqual(open(self.state, "rb").read(), before)
        self.assertIn("LEGACY_BINDINGS_DB_FREEZE", buf.getvalue())

    def test_runtime_param_and_intraday_wiring(self):
        # 运行态接线：legacy_position_codes 属于 RUNTIME_PARAM_KEYS（不进静态
        # base），且盘中变更检测能识别该列表变化并触发重烘投递。
        self.assertIn("legacy_position_codes", hr.RUNTIME_PARAM_KEYS)
        self.assertNotIn("legacy_position_codes", hr.RETIRED_PARAM_KEYS)
        runtime = {"params": {"legacy_position_codes": ["301600"],
                              "stale_order_sec": 600}}
        base = {"params": {"stale_order_sec": 600}}
        merged, _ = hr.merge_static_params(runtime, base)
        self.assertEqual(merged["params"]["legacy_position_codes"], ["301600"])
        plan = {DAY: {"301600": {"cost": 10.0}}}
        params = {"legacy_position_codes": []}
        changed, snap = hr.tp_intraday_changed(plan, params, {})
        self.assertFalse(changed)
        self.assertEqual(snap["legacy_codes"], [])
        self.assertTrue(hr.tp_intraday_changed(
            plan, {"legacy_position_codes": ["301600"]}, snap)[0])
        snap.pop("legacy_codes")
        self.assertFalse(hr.tp_intraday_changed(plan, params, snap)[0])
        self.assertTrue(hr.tp_intraday_changed(
            plan, {"legacy_position_codes": ["301600"]}, snap)[0])

    def test_static_files_do_not_contain_legacy_list(self):
        with open(os.path.join(GATEWAY, "local_executor_params.json"),
                  encoding="utf-8") as fh:
            self.assertNotIn("legacy_position_codes", json.load(fh)["params"])
        with open(os.path.join(GATEWAY, "local_executor.py"), encoding="utf-8") as fh:
            src = fh.read()
        baked = src.split("# ==== BAKED PARAMS BEGIN ====", 1)[1].split(
            "# ==== BAKED PARAMS END ====", 1)[0]
        self.assertNotIn("legacy_position_codes", baked)
        with open(os.path.join(REPO, "internal", "config", "carrier_knobs.go"),
                  encoding="utf-8") as fh:
            self.assertNotIn("legacy_position_codes", fh.read())


class _LegacyRoundCtx(object):
    """run_round 最小上下文替身：给 tick，不提供 instrument 板价。"""

    def __init__(self, tick):
        self._tick = tick

    def get_full_tick(self, symbols):
        return dict((s, dict(self._tick)) for s in symbols)

    def get_market_data_ex(self, *args, **kwargs):
        return {}

    def get_instrument_detail(self, code):
        raise RuntimeError("no instrument")


class LegacyRebuyRunRoundTest(unittest.TestCase):
    """§361：老仓卖出后的当日回补同样被 stop_loss_rebuy_block 拦下。"""

    @classmethod
    def setUpClass(cls):
        builder = os.path.join(REPO, "scripts", "build_local_executor.py")
        cls.dir = tempfile.mkdtemp()
        proc = subprocess.run([sys.executable, builder, "--target", "sandbox",
                               "--out-dir", cls.dir],
                              capture_output=True, text=True, cwd=REPO)
        path = ""
        for token in (proc.stdout + proc.stderr).replace("\n", " ").split():
            if token.startswith("artifact="):
                path = token.split("=", 1)[1]
        if proc.returncode != 0 or not path:
            raise AssertionError("sandbox build failed: %s"
                                 % (proc.stdout + proc.stderr)[-800:])
        spec = importlib.util.spec_from_file_location("sandbox_legacy_round", path)
        cls.mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.mod)
        cls.saved_params = dict(cls.mod.PARAMS)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.dir, ignore_errors=True)

    def setUp(self):
        # run_round 夹具：把外部取数、券商交互和规则函数全部换成桩，只留
        # 回补闸与时段/卖链逻辑本身；PARAMS 每次回到 bare 快照再覆盖。
        m = self.mod
        m.PARAMS.clear()
        m.PARAMS.update(self.saved_params)
        m.PARAMS.update({
            "signal_codes": {"stop_loss": "SL", "reduce_position": "RD",
                             "take_profit": "TP", "take_profit_clear": "TT"},
            "stop_loss_rebuy_block": True,
            "tp_rebuy_block": True,
            "session_windows": [["09:30", "11:30"], ["13:00", "14:52"]],
            "non_trading_weekdays": [5, 6],
            "closed_days": [],
            "symbols": ["301600.SZ"],
            "hot_pool": {},
            "lot_size": 100,
            "emergency_stop": False,
            "rule_arm": {},
            "_PORTED_RULES_FORCED_OFF": True,
            "t_enabled": False,
            "side_policy_enabled": False,
            "legacy_position_codes": ["301600"],
            "tp_plan": {DAY: {"301600": {"limit_pct": 19.9, "prev_close": 84.0}}},
        })
        for key in ("sell_confirm_window_min",
                    "sell_confirm_window_min_stop_loss",
                    "sell_confirm_window_min_take_profit_clear",
                    "sell_confirm_window_cap_min",
                    "sell_confirm_close_reserve_min"):
            m.PARAMS.pop(key, None)
        m._PORTED_RULES.clear()
        m._STATE.clear()
        m._STATE.update({
            "acct": "8001", "acct_ok": True, "acct_type": "", "ops": [],
            "cancel_tried": [], "warned": {}, "last_round": 0.0,
            "sent": set(), "buy_intents": set(), "buy_amounts": {},
            "buy_seen": {}, "basis": {}, "basis_day": "",
            "sell_obs": {}, "sell_obs_day": "",
            "stop_fired": set(), "tp_fired": set(), "tp_stage_mem": {},
        })
        self.placed = []
        moment = datetime(2026, 12, 17, 10, 30, 0,
                          tzinfo=timezone(timedelta(hours=8)))
        self.moment = moment
        # 外部取数与副作用全部换桩，本用例只验证老仓买信号的闸门判定。
        m._now_ts = lambda: moment.timestamp()
        m._live_orders = lambda: ([], True)
        m._positions = lambda: {}
        m._cash = lambda: 100000.0
        m._account_total_asset = lambda: 100000.0
        m._deals = lambda: []
        m._probe_price_channels = lambda *a, **k: None
        m._subscribe_held = lambda *a, **k: None
        m._subscribe_1m_held = lambda *a, **k: None
        m._batch_ticks = lambda *a, **k: None
        m._flow_round_prepare = lambda *a, **k: None
        m._side_round_prepare = lambda *a, **k: None
        m._flow_readout = lambda *a, **k: None
        m._tp_readout = lambda *a, **k: None
        m._port_sell_readout = lambda *a, **k: None
        m._line_shift_readout = lambda *a, **k: None
        m._pump_legacy_downloads = lambda *a, **k: None
        m._reconcile_session_intents = lambda *a, **k: None
        m._open_buys_settle = lambda *a, **k: None
        m.cancel_leg = lambda *a, **k: []
        m._place = lambda ctx, signal: (self.placed.append(dict(signal)) or True, "ok")
        m.rule_pullback_buy = lambda p, c: {
            "side": "buy", "symbol": "301600.SZ", "short_code": "BK301600",
            "qty": 100, "price": 82.0, "amount": 8200.0}
        m.rule_take_profit = lambda p, c: None
        m.rule_take_profit_clear = lambda p, c: None
        m.rule_reduce_position = lambda p, c: None
        m.rule_stop_loss = lambda p, c: None
        m.rule_no_new_order_window = lambda p, c: (True, "")
        m.rule_ops_frequency_ok = lambda p, c: True
        m.rule_fillable = lambda p, c, side: (True, "")

    def tearDown(self):
        self.mod.PARAMS.clear()
        self.mod.PARAMS.update(self.saved_params)

    def test_rebuy_block_applies_to_legacy(self):
        # 老仓绑定只豁免新增止盈/止损档位；卖出后的当日回补闸仍然生效。
        self.mod._STATE["stop_fired"].add((DAY, "301600"))
        tick = {"lastPrice": 82.0, "lastClose": 84.0, "open": 83.0,
                "high": 84.0, "low": 81.5, "volume": 100000,
                "amount": 8200000.0, "askPrice": [82.01], "bidPrice": [82.0]}
        summary = self.mod.run_round(_LegacyRoundCtx(tick), self.moment)
        self.assertEqual(self.placed, [])
        self.assertIn("stop_loss_rebuy_block",
                      [s["reason"] for s in summary["skipped"]])


if __name__ == "__main__":
    unittest.main()
