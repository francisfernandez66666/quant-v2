# test_seesaw_correct_hold_only_20261231.py -- WP1 / 484 seesaw eligibility.
# 中文注释；与 test_seesaw_20261208.py 同一 importlib 装载方式。
import importlib.util
import json
import os
import sqlite3
import tempfile
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
SRC = os.path.join(REPO, "scripts", "carrier_hot_reload_gz.py")


def _load_module():
    spec = importlib.util.spec_from_file_location("hr_seesaw_20261231", SRC)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class SeesawCorrectHoldOnlyTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.m = _load_module()

    # 逐票末根日期与来源指纹必须可证，缺 bars 时如实返回 None。
    def test_bars_asof_per_symbol_and_digest(self):
        pre = {
            "000001": {"bars_seq": {"scale": 1000, "source": "qmt", "rows": [
                [10000, 9900, 10000, 100, 1000, 20261229],
                [10100, 9900, 10050, 100, 1000, 20261230]]}},
            "000002": {"bars_seq": {"scale": 1000, "source": "baostock", "rows": [
                [10000, 9900, 10000, 100, 1000, 20261224],
                [10100, 9900, 10050, 100, 1000, 20261230]]}},
        }
        meta = self.m._bars_asof(pre)
        self.assertEqual(meta["per_code"], {"000001": 20261230, "000002": 20261230})
        self.assertEqual(meta["asof_min"], 20261230)
        self.assertEqual(meta["n"], 2)
        self.assertTrue(meta["source_digest"])
        self.assertEqual(self.m._bars_asof({})["asof_min"], None)

    def test_defensive_hold_ok_fact_gate(self):
        m = self.m
        self.assertTrue(m._defensive_hold_ok(1.2, "strong", 0.7, 0.5, 0.0))
        self.assertFalse(m._defensive_hold_ok(0.0, "strong", 0.7, 0.5, 0.0))
        self.assertFalse(m._defensive_hold_ok(-2.08, "strong", 0.7, 0.5, 0.0))
        self.assertFalse(m._defensive_hold_ok(1.2, "retreat", 0.7, 0.5, 0.0))
        self.assertFalse(m._defensive_hold_ok(1.2, "strong", 0.4, 0.5, 0.0))
        self.assertFalse(m._defensive_hold_ok(float("nan"), "strong", 0.7, 0.5, 0.0))

    def test_turning_to_defense_exact_exit(self):
        m = self.m
        # 负 diff / 负 slope 且前态 turning_to_defense：保持（滞回）。
        self.assertEqual(m._seesaw_state(2.0, 3.0, -1.0, 0.5, "turning_to_defense", 2.0, 1.0),
                         "turning_to_defense")
        # diff >= 0 或 slope >= 0：精确退出回 balanced（不同轮二次翻成 offense）。
        self.assertEqual(m._seesaw_state(2.0, 2.0, -2.0, 0.0, "turning_to_defense", 2.0, 1.0),
                         "balanced")
        self.assertEqual(m._seesaw_state(2.1, 2.0, -2.0, -1.0, "turning_to_defense", 2.0, 1.0),
                         "balanced")
        self.assertEqual(m._seesaw_state(1.0, 3.0, 0.0, 0.0, "turning_to_defense", 2.0, 1.0),
                         "balanced")
        self.assertEqual(m._seesaw_state(None, None, None, None, "turning_to_defense", 2.0, 1.0),
                         "balanced")

    def test_calendar_coverage_holes_and_duplicates(self):
        fd, path = tempfile.mkstemp(prefix="hr-cal-", suffix=".db")
        os.close(fd)
        try:
            conn = sqlite3.connect(path)
            conn.execute("CREATE TABLE trade_cal (cal_date TEXT, is_open INTEGER)")
            conn.executemany("INSERT INTO trade_cal VALUES (?,?)", [
                ("20261229", 1), ("20261230", 1), ("20261231", 1)])
            conn.commit()
            self.assertTrue(self.m._calendar_coverage(conn, "20261229", "20261231")["complete"])
            # 仅 max/min 存在但中间缺日 → complete=False（不拿 MAX 假装覆盖完整）。
            conn.execute("CREATE TABLE cal_bad (cal_date TEXT, is_open INTEGER)")
            conn.executemany("INSERT INTO cal_bad VALUES (?,?)", [
                ("20261229", 1), ("20261231", 1)])
            conn.commit()
            self.assertFalse(self.m._calendar_coverage(conn, "20261229", "20261231", "cal_bad")["complete"])
            conn.execute("INSERT INTO cal_bad VALUES ('20261230', 1)")
            conn.execute("INSERT INTO cal_bad VALUES ('20261230', 1)")
            conn.commit()
            self.assertFalse(self.m._calendar_coverage(conn, "20261229", "20261231", "cal_bad")["complete"])
            conn.close()
        finally:
            os.unlink(path)

    # 决策资格与 episode 版本必须进入日内 diff/digest，连续行情读数仍排除。
    def test_intraday_keys_and_digest_include_new_facts(self):
        m = self.m
        for key in ("manual_lock", "manual_lock_known", "idle_hold_sessions",
                    "idle_calendar_asof", "idle_calendar_complete",
                    "idle_exit_episode_version", "idle_action_quality"):
            self.assertIn(key, m.TP_INTRADAY_ROW_KEYS)
        p1 = {"20261231": {"000513": {"strategy": "dragon", "open_date": "2026-12-20",
                                      "stage": 0, "manual": False, "tp_pct": None,
                                      "open_price": 10.0, "manual_lock_known": True}}}
        row1 = p1["20261231"]["000513"]
        p2 = {"20261231": {"000513": dict(row1, manual_lock_known=False)}}
        self.assertNotEqual(m.tp_plan_digest(p1), m.tp_plan_digest(p2))
        p3 = {"20261231": {"000513": dict(row1, idle_hold_sessions=8)}}
        self.assertNotEqual(m.tp_plan_digest(p1), m.tp_plan_digest(p3))
        p4 = {"20261231": {"000513": dict(row1,
                                          idle_exit_episode_version="abc",
                                          idle_action_quality="def")}}
        self.assertNotEqual(m.tp_plan_digest(p1), m.tp_plan_digest(p4))
        # 连续行情读数仍不进 digest。
        p5 = {"20261231": {"000513": dict(row1, peak=99.99)}}
        self.assertEqual(m.tp_plan_digest(p1), m.tp_plan_digest(p5))
        _, snap = m.tp_intraday_changed(p1, {}, {})
        self.assertIn("action", snap)

    # 每次烘焙写 opslog 且有界 history（最近 20 条，不含凭据）。
    def test_opslog_and_history_written(self):
        m = self.m
        tmp = tempfile.mkdtemp(prefix="hr-seesaw-")
        old_state, old_dir = m.SEESAW_STATE, m.DATA_DIR
        try:
            m.SEESAW_STATE = os.path.join(tmp, "seesaw_state.json")
            m.DATA_DIR = tmp
            os.makedirs(os.path.join(tmp, "opslog"), exist_ok=True)
            m._save_seesaw_prev("turning_to_defense", {"diff": -1.0, "slope": -1.5,
                                                       "bars_asof": 20261230})
            m._save_seesaw_prev("balanced", {"diff": 0.0, "slope": 0.0,
                                             "bars_asof": 20261230})
            doc = json.load(open(m.SEESAW_STATE, encoding="utf-8"))
            self.assertEqual(doc["state"], "balanced")
            self.assertEqual(len(doc["history"]), 2)
            self.assertEqual(doc["history"][0]["bars_asof"], 20261230)
            m._opslog_line("quant", "HOTRELOAD_SEESAW state=balanced")
            log = os.path.join(tmp, "opslog", "opslog-%s.log" % m._shared_day())
            self.assertIn("HOTRELOAD_SEESAW state=balanced", open(log, encoding="utf-8").read())
        finally:
            m.SEESAW_STATE, m.DATA_DIR = old_state, old_dir


if __name__ == "__main__":
    unittest.main()
