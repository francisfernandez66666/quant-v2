# test_hotreload_tp_plan.py — §TP-LADDER 云端烘参链的行为锁（2026-11-24）。
#
# 载体没有磁盘（券商禁令）、每次投递都把内存清空、柜台 POSITION 行又不带入场战法与峰值，
# 所以"这只票的止盈梯子走到第几档"只能由云端每轮从 live.db 的成交重放出来：
#
#   开仓日/入场战法 = 净头寸从 0 变正的那一笔买单的 `buy:<码>:<战法>:<日>`；
#   Stage 1        = 成交里出现过 `sell:<码>:tp:<日>`（qmt.go 卖出补链写的）；
#   峰值           = max(real_positions.highest_price, 开仓日至今 daily.high)。
#
# 本文件锁四件事：
#   1. 重放口径：部分卖出不重置开仓日，清仓后的下一笔买入才是新一轮（Stage 回 0）；
#   2. 战法 → 止盈点：龙头 30（账上显式值优先）、双凸 15、龙回头 25；没有止盈点的战法
#      必须留 None（走峰值回撤档），**绝不**硬凑一个数；
#   3. 弃权方向：库读不到 → 空表（载体整条阶梯失效但不乱动仓），没有可归属买单 → manual；
#   4. 指纹只认静态三元组：峰值每天在变，把它算进 sha 会让每个整点都投递一次
#      ——而一次投递＝盒子客户端一次有序重启。
#
# English: behaviour locks for the cloud-side take-profit plan bake (replay, points,
# fail-closed direction, and a digest that ignores the daily-moving peak).
import importlib.util
import json
import os
import shutil
import sqlite3
import tempfile
import unittest
from datetime import datetime, timedelta, timezone

HR_PATH = os.path.join(os.path.dirname(__file__), "..", "..", "scripts",
                       "carrier_hot_reload_gz.py")
spec = importlib.util.spec_from_file_location("hotreload_tp_plan_test", HR_PATH)
hr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(hr)

# 与生产 `_shared_day()` 同源：北京墙钟固定 UTC+8，不依赖宿主机本地时区。
# 否则 CI/门禁 `TZ=UTC` 在 CST 00:00–08:00 窗口会把夹具日算成前一天（§TZ-RACE-CI）。
NOW = datetime.now(timezone(timedelta(hours=8)))
TODAY_DASH = NOW.strftime("%Y-%m-%d")
TODAY = NOW.strftime("%Y%m%d")
OPEN_DASH = "2026-11-20"

DRAGON = "600519"
DOUBLE_BUMP = "002415"
FAC = "000797"
MANUAL = "000680"
CLOSED = "000009"


def _live_db(path):
    """One live.db with just the three tables bake_tp_plan reads."""
    conn = sqlite3.connect(path)
    # D2（2026-11-25）起 bake_tp_plan 还要读 price 当止盈 pnl 的分母，夹具必须同形，
    # 否则整条 SELECT 抛 "no such column" 被 fail-closed 吞成空计划（假红）。
    conn.execute("CREATE TABLE fills (id INTEGER PRIMARY KEY AUTOINCREMENT, user_id TEXT,"
                 " code TEXT, side TEXT, qty INTEGER, traded_at TEXT, signal_id TEXT,"
                 " price REAL, fee REAL, trade_id TEXT)")
    conn.execute("CREATE TABLE real_positions (user_id TEXT, ts_code TEXT, qty INTEGER,"
                 " highest_price REAL)")
    conn.execute("CREATE TABLE daily (ts_code TEXT, trade_date TEXT, high REAL, close REAL)")
    # HUANGTAI-TP-AUDIT-20261207: limit_pct is baked from stocks.name (ST first),
    # so the fixture needs the lookup table the production query reads.
    conn.execute("CREATE TABLE stocks (ts_code TEXT, name TEXT)")
    rows = [
        # 龙头：11-20 建仓，今天卖掉一半（TP）⇒ Stage 1。
        ("buy:%s:dragon:%s" % (DRAGON, OPEN_DASH), DRAGON, "买入", 1000, OPEN_DASH + " 09:35:00", 12.0),
        ("sell:%s:tp:%s" % (DRAGON, TODAY_DASH), DRAGON, "卖出", 500, TODAY_DASH + " 10:12:00", 13.0),
        # 双凸：今天新建仓，还没卖过。
        ("buy:%s:double_bump:%s" % (DOUBLE_BUMP, TODAY_DASH), DOUBLE_BUMP, "买入", 600,
         TODAY_DASH + " 09:41:00", 21.0),
        # 因子综合（没有战法止盈点）。
        ("buy:%s:fac_160:%s" % (FAC, OPEN_DASH), FAC, "买入", 1100, OPEN_DASH + " 10:02:00", 9.0),
        # 已清仓：买入 + 全部卖出，不得出现在计划里。
        ("buy:%s:fac_160:%s" % (CLOSED, OPEN_DASH), CLOSED, "买入", 800, OPEN_DASH + " 09:50:00", 8.0),
        ("sell:%s:tt:%s" % (CLOSED, TODAY_DASH), CLOSED, "卖出", 800, TODAY_DASH + " 09:31:00", 8.5),
    ]
    for signal_id, code, side, qty, at, price in rows:
        conn.execute("INSERT INTO fills (user_id, code, side, qty, traded_at, signal_id, price)"
                     " VALUES (?,?,?,?,?,?,?)", ("u_owner", code, side, qty, at, signal_id, price))
    for code, qty, high in ((DRAGON, 500, 12.5), (DOUBLE_BUMP, 600, 21.0),
                            (FAC, 1100, 9.2), (MANUAL, 2100, 8.8)):
        conn.execute("INSERT INTO real_positions VALUES (?,?,?,?)", ("u_owner", code, qty, high))
    # daily.trade_date 是**紧凑**形态（20261124）；flow 表才是带横线的。查错形状＝
    # 峰值永远只剩券商那条腿，而它只跟成交价 ⇒ 阶梯的"跟峰值"退化成"跟成交价"。
    conn.execute("INSERT INTO daily (ts_code, trade_date, high, close) VALUES (?,?,?,?)",
                 (DRAGON + ".SH", OPEN_DASH.replace("-", ""), 11.0, 10.5))
    conn.execute("INSERT INTO daily (ts_code, trade_date, high, close) VALUES (?,?,?,?)",
                 (DRAGON + ".SH", TODAY, 13.4, 13.0))
    conn.execute("INSERT INTO daily (ts_code, trade_date, high, close) VALUES (?,?,?,?)",
                 (DOUBLE_BUMP + ".SZ", TODAY, 22.2, 21.5))
    for ts_code, nm in ((DRAGON + ".SH", "贵州茅台"), (DOUBLE_BUMP + ".SZ", "海康威视"),
                        (FAC + ".SZ", "中国武夷"), (MANUAL + ".SZ", "锦州港"),
                        (CLOSED + ".SZ", "中国宝安")):
        conn.execute("INSERT INTO stocks VALUES (?,?)", (ts_code, nm))
    conn.commit()
    conn.close()


class TestBakeTPPlan(unittest.TestCase):
    """烘参主腿：重放口径 / 战法止盈点 / 弃权方向 / 指纹只认静态三元组。"""

    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        os.makedirs(os.path.join(self.dir, "qmt_gateway"))
        self.params_path = os.path.join(self.dir, "qmt_gateway",
                                        "local_executor_params.json")
        with open(self.params_path, "w", encoding="utf-8") as fh:
            json.dump({"params": {"tp_dragon_take_profit_pct": 30,
                                  "tp_double_bump_take_profit_pct": 15,
                                  "tp_dragon_return_take_profit_pct": 25,
                                  # HUANGTAI-TP-AUDIT-20261207: the limit_pct bake reads
                                  # the already-baked board table (same values as the
                                  # production params file).
                                  "t_limit_pct_main": 9.9, "t_limit_pct_wide": 19.9,
                                  "t_limit_pct_star": 19.9, "t_limit_pct_bse": 29.9,
                                  "t_st_markers": ["ST"],
                                  "t_wide_board_prefixes": ["30", "68"],
                                  "t_bse_board_prefixes": ["4", "8", "92"]}}, fh)
        self.db = os.path.join(self.dir, "live.db")
        _live_db(self.db)
        self.keep = (hr.BUILD_DIR, hr.LIVE_DB, hr.HOTRELOAD_DB, hr.ACCOUNT_UID, hr.DATA_DIR)
        hr.BUILD_DIR = self.dir
        hr.LIVE_DB = self.db
        hr.HOTRELOAD_DB = self.db
        hr.ACCOUNT_UID = "u_owner"
        # §HUANGTAI §3.6：烘参链的准入是"分配过盒子 key"；夹具必须同形，否则
        # bake_tp_plan 直接返回空表（那不是产品缺陷，是夹具缺文件）。
        hr.DATA_DIR = self.dir
        acct = os.path.join(self.dir, "accounts", "u_owner")
        os.makedirs(acct, exist_ok=True)
        with open(os.path.join(acct, "box_key.json"), "w", encoding="utf-8") as fh:
            json.dump({"uid": "u_owner", "key_id": "k-test",
                       "allocated_at": "2026-12-07T10:00:00Z"}, fh)

    def tearDown(self):
        (hr.BUILD_DIR, hr.LIVE_DB, hr.HOTRELOAD_DB, hr.ACCOUNT_UID, hr.DATA_DIR) = self.keep

    def _plan(self, qc=None):
        plan = hr.bake_tp_plan(qc if qc is not None else {})
        self.assertEqual(list(plan.keys()), [TODAY],
                         "the plan is day-keyed (stale days must not leak into the box)")
        return plan[TODAY]

    # ---- ① 重放口径 -------------------------------------------------------
    def test_partial_sale_keeps_the_open_day_and_moves_the_stage(self):
        per = self._plan()
        row = per[DRAGON]
        self.assertEqual(row["open_date"], OPEN_DASH)
        self.assertEqual(row["strategy"], "dragon")
        self.assertEqual(row["stage"], 1, "a TP fill means the half was already sold")
        self.assertFalse(row["manual"])

    def test_closed_position_is_not_in_the_plan(self):
        per = self._plan()
        self.assertNotIn(CLOSED, per)

    def test_peak_is_the_max_of_broker_reading_and_daily_high(self):
        per = self._plan()
        self.assertAlmostEqual(per[DRAGON]["peak"], 13.4,
                               msg="today's daily high is above the broker's highest_price")
        self.assertAlmostEqual(per[DOUBLE_BUMP]["peak"], 22.2)
        self.assertAlmostEqual(per[FAC]["peak"], 9.2)

    def test_payload_carries_cost_prev_close_and_limit_pct(self):
        """HUANGTAI-TP-AUDIT-20261207：载体侧三类新原料必须随计划一起下发。

        `cost` 是 fills 实时重放值（裁决 #2）；`prev_close` / `limit_pct` 是盒内
        限价三级降级的第 2 档原料（裁决 #1）。三者都不进 digest（每天/每笔会变），
        但少了它们载体只能弃权，事故形状就会原样回来。
        """
        per = self._plan()
        self.assertAlmostEqual(per[DRAGON]["cost"], 12.0, places=6,
                               msg="1000@12 买 + 500 卖 ⇒ 剩 500 股，成本额 6000 ⇒ 12.00")
        self.assertAlmostEqual(per[DRAGON]["prev_close"], 10.5, places=4,
                               msg="today's close must NOT be used as prev_close")
        self.assertAlmostEqual(per[DRAGON]["limit_pct"], 9.9, places=4,
                               msg="600519 is a 10cm main-board name")

    def test_baked_limit_pct_uses_board_band_for_st_and_blank_names(self):
        """§DRAGON-UPSTOP-FIX：2026-07-06 起 ST 与同板块普通股同档（主板 9.9/双创 19.9/北交 29.9）；
        名称不参与板宽，空名/缺 stocks 行同样按代码前缀返回。"""
        with open(self.params_path, "r", encoding="utf-8") as fh:
            prm = json.load(fh)["params"]
        self.assertEqual(hr._baked_limit_pct(prm, "600519", "*ST某某"), 9.9)
        self.assertEqual(hr._baked_limit_pct(prm, "300001", "*ST某某"), 19.9)
        self.assertEqual(hr._baked_limit_pct(prm, "830000", "*ST北交"), 29.9)
        self.assertEqual(hr._baked_limit_pct(prm, "600519", ""), 9.9)
        self.assertEqual(hr._baked_limit_pct(prm, "600519", "   "), 9.9)
        self.assertEqual(hr._baked_limit_pct(prm, "300001", None), 19.9)
        self.assertEqual(hr._baked_limit_pct(prm, "600519", "贵州茅台"), 9.9)
        self.assertEqual(hr._baked_limit_pct(prm, "300001", "宁德时代"), 19.9)
        self.assertEqual(hr._baked_limit_pct(prm, "830000", "北交所"), 29.9)
        # 全量计划每行（含手动仓）恒有 limit_pct 键（值可 None）。
        per = self._plan()
        for code, row in per.items():
            self.assertIn("limit_pct", row, code)

    # ---- ② 战法 → 止盈点（§14.1 起全部关闭）--------------------------------
    def test_strategy_points_disabled(self):
        """§14.1：取消固定止盈后，所有战法的 tp_pct 必须为 None。

        载体阶梯只能靠峰值回撤触发；任何非 None 的 tp_pct 都会把「到点卖一半」重新打开。
        """
        per = self._plan()
        self.assertIsNone(per[DRAGON]["tp_pct"], "dragon fixed TP retired (§14.1)")
        self.assertIsNone(per[DOUBLE_BUMP]["tp_pct"], "double_bump fixed TP retired (§14.1)")
        self.assertIsNone(per[FAC]["tp_pct"],
                          "fac_* never had a strategy point -> peak-retrace ladder")
        self.assertEqual(per[DOUBLE_BUMP]["stage"], 0, "a fresh position starts at stage 0")

    def test_explicit_account_value_does_not_reopen_tp(self):
        """§14.1 方案 A：账号显式写的止盈点也不再生效（键保留、盒子不读）。"""
        qc = {"rules": {"strategy": {"dragon": {"take_profit_pct": 22}}}}
        self.assertIsNone(self._plan(qc)[DRAGON]["tp_pct"],
                          "explicit account TP must not reopen a retired fixed TP")

    def test_dragon_return_fraction_is_converted_once(self):
        qc = {"rules": {"strategy": {"dragon_return": {"take_profit_pct": 0.25}}}}
        self.assertEqual(hr._tp_explicit_pct(qc, "dragon_return"), 25.0)

    def test_missing_knob_abstains_instead_of_guessing(self):
        with open(self.params_path, "w", encoding="utf-8") as fh:
            json.dump({"params": {}}, fh)
        per = self._plan()
        self.assertIsNone(per[DRAGON]["tp_pct"],
                          "no baked point -> the ladder must not invent one")

    # ---- ③ 弃权方向 -------------------------------------------------------
    def test_position_without_attributable_buy_is_manual(self):
        per = self._plan()
        self.assertTrue(per[MANUAL]["manual"], "no buy fill -> manual, the legs leave it alone")
        self.assertIsNone(per[MANUAL]["tp_pct"])
        self.assertEqual(per[MANUAL]["stage"], 0)

    def test_unreadable_ledger_returns_empty_plan(self):
        hr.LIVE_DB = os.path.join(self.dir, "missing.db")
        self.assertEqual(hr.bake_tp_plan({}), {},
                         "fail-closed: no ledger -> no plan -> the carrier ladder abstains")
        self.assertEqual(hr.tp_plan_digest({}), "")

    # ---- ④ 指纹只认静态三元组 ---------------------------------------------
    def test_plan_is_a_runtime_param(self):
        self.assertIn("tp_plan", hr.RUNTIME_PARAM_KEYS)

    def test_digest_ignores_the_peak(self):
        per = self._plan()
        first = hr.tp_plan_digest({TODAY: per})
        moved = {TODAY: {code: dict(row) for code, row in per.items()}}
        moved[TODAY][DRAGON]["peak"] = 99.9
        self.assertEqual(hr.tp_plan_digest(moved), first,
                         "a peak-only change must not re-bake (a re-bake restarts the client)")

    def test_digest_tracks_stage_and_presence(self):
        per = self._plan()
        first = hr.tp_plan_digest({TODAY: per})
        staged = {TODAY: {code: dict(row) for code, row in per.items()}}
        staged[TODAY][DOUBLE_BUMP]["stage"] = 1
        self.assertNotEqual(hr.tp_plan_digest(staged), first)
        without = {TODAY: {code: row for code, row in per.items() if code != DRAGON}}
        self.assertNotEqual(hr.tp_plan_digest(without), first)

    def test_digest_is_stable_across_key_order(self):
        per = self._plan()
        reordered = {TODAY: {code: per[code] for code in reversed(list(per))}}
        self.assertEqual(hr.tp_plan_digest(reordered), hr.tp_plan_digest({TODAY: per}))


class TestRetiredParamKeys(unittest.TestCase):
    """`take_profit_ratio` 必须真的从盒子上消失（不是"没人读"）。"""

    def _doc(self, params):
        return {"strategy_version": "v168-20261124", "params": dict(params)}

    def test_retired_key_in_runtime_is_dropped_not_kept(self):
        base = self._doc({"stale_order_sec": 600})
        runtime = self._doc({"stale_order_sec": 600, "take_profit_ratio": 1.05})
        merged, patched = hr.merge_static_params(runtime, base)
        self.assertNotIn("take_profit_ratio", merged["params"],
                         "a retired knob must not survive the merge")
        self.assertNotIn("take_profit_ratio", [k for k, _old, _new in patched])

    def test_retired_key_in_base_is_dropped_too(self):
        base = self._doc({"take_profit_ratio": 1.05, "stale_order_sec": 600})
        merged, _ = hr.merge_static_params(self._doc({}), base)
        self.assertNotIn("take_profit_ratio", merged["params"])

    def test_retirement_does_not_widen_into_a_wildcard(self):
        """只有点名退役的键被删；base 不认识的新运行态键照旧保留（11-12 池子教训）。"""
        base = self._doc({"stale_order_sec": 600})
        runtime = self._doc({"brand_new_runtime": {"x": 1}})
        merged, _ = hr.merge_static_params(runtime, base)
        self.assertEqual(merged["params"]["brand_new_runtime"], {"x": 1})


if __name__ == "__main__":
    unittest.main()


class TpIntradayDiffTest(unittest.TestCase):
    """§HUANGTAI §7.3：intraday_priority 的持仓参数白名单。

    只有"会改变卖出决策"的键参与 diff：成本/止盈点/阶段/段起点/手工标记 + 观察窗参数。
    peak/prev_close/limit_pct 每天或每轮都变，算进去会让每次积分烘焙都重启盒子客户端。
    """

    def _snap(self, **row):
        base = {"cost": 10.0, "tp_pct": None, "stage": 0, "open_price": 10.0,
                "manual": False, "peak": 11.0, "prev_close": 9.0, "limit_pct": 9.9}
        base.update(row)
        plan = {TODAY: {"600519": base}}
        params = {"sell_confirm_rounds": 2, "sell_confirm_sec": 60,
                  "sell_confirm_rebound_pct": 0.7, "tp_sell_price_mode": "line",
                  "tp_cost_gate_enabled": True, "tp_fee_buffer_pct": 0.1}
        return plan, params

    def test_first_snapshot_does_not_force_intraday(self):
        plan, params = self._snap()
        changed, snap = hr.tp_intraday_changed(plan, params, {})
        self.assertFalse(changed)
        self.assertIn("600519", snap["rows"])

    def test_cost_or_window_change_forces_intraday(self):
        plan, params = self._snap()
        _, snap = hr.tp_intraday_changed(plan, params, {})
        p2, params2 = self._snap(cost=10.5)
        self.assertTrue(hr.tp_intraday_changed(p2, params2, snap)[0])
        params3 = dict(params, sell_confirm_rounds=3)
        self.assertTrue(hr.tp_intraday_changed(plan, params3, snap)[0])

    def test_peak_and_prev_close_are_excluded(self):
        plan, params = self._snap()
        _, snap = hr.tp_intraday_changed(plan, params, {})
        p2, _ = self._snap(peak=99.0, prev_close=1.0, limit_pct=4.9)
        self.assertFalse(hr.tp_intraday_changed(p2, params, snap)[0],
                         "daily-moving keys must not force an intraday client restart")

    def test_legacy_codes_snapshot_and_old_snapshot_compat(self):
        plan, params = self._snap()
        _, snap = hr.tp_intraday_changed(plan, params, {})
        # 2026-12-29: legacy bindings removed; snapshot never carries the key.
        self.assertNotIn("legacy_codes", snap)
        params_legacy = dict(params, legacy_position_codes=["301600"])
        # Stale runtime key params must not force an intraday restart.
        self.assertFalse(hr.tp_intraday_changed(plan, params_legacy, snap)[0])
        # Old snapshot carrying the removed key is compatible (no false change).
        old_snap = dict(snap)
        old_snap["legacy_codes"] = ["301600"]
        self.assertFalse(hr.tp_intraday_changed(plan, params, old_snap)[0])
