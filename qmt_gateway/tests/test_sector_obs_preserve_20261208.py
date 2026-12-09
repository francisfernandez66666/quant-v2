# test_sector_obs_preserve_20261208.py — §W10 四象限观测落表的重复烘焙行为锁（2026-12-08）。
#
# 现场缺陷（生产 20261208 实读）：sector_quadrant_obs 当天 34 行里只有
# rps20/breadth/state/params_json 有值，mom5/mom20/crowd/crowd_pct 全是 NULL。
# 两层成因，两个都必须锁住：
#
#   ① 合并方向反了：旧代码先把**当天自己刚写的行**读回来当"已发布阈值表"，
#      再只补"表里没有的板块" ⇒ 本轮真算出来的动量/拥挤度被丢弃；落表又把
#      缺失列写成 NULL。现在读的是**严格早于今天**的最近一日，且本轮计算恒优先。
#   ② 落表是 INSERT OR REPLACE：整行替换会把研究链回填的 fwd1/fwd3/fwd5/amp_pct
#      一并抹成 NULL。现在 ON CONFLICT(day,sector) 只更新本节拍自己算的九列。
#
# English: behaviour locks for the sector-quadrant observation write. Reads must be bounded to
# days strictly before today (never feed today's own rows back), fresh readings must always win,
# and a re-bake must upsert only its own columns so the forward/amplitude backfill survives.
import importlib.util
import os
import shutil
import sqlite3
import tempfile
import unittest

HR_PATH = os.path.join(os.path.dirname(__file__), "..", "..", "scripts",
                       "carrier_hot_reload_gz.py")
spec = importlib.util.spec_from_file_location("hotreload_sector_obs_test", HR_PATH)
hr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(hr)

SCHEMA = """CREATE TABLE sector_quadrant_obs (
    day TEXT NOT NULL, sector TEXT NOT NULL,
    rps20 REAL, mom5 REAL, mom20 REAL, crowd REAL, crowd_pct REAL, breadth REAL,
    state TEXT, fwd1 REAL, fwd3 REAL, fwd5 REAL, amp_pct REAL,
    params_json TEXT, created_at TEXT,
    PRIMARY KEY (day, sector))"""

PARAMS = {"sector_rps_strong": 70, "sector_crowd_hot": 80,
          "sector_breadth_line": 0.5, "sector_min_members": 5}


class TestSectorObsPreserve(unittest.TestCase):
    """重复烘焙不许把本轮读数或研究回填写成 NULL。"""

    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        self.db = os.path.join(self.dir, "live.db")
        conn = sqlite3.connect(self.db)
        conn.execute(SCHEMA)
        conn.commit()
        conn.close()
        self.keep = hr.LIVE_DB
        hr.LIVE_DB = self.db

    def tearDown(self):
        hr.LIVE_DB = self.keep

    # ---- 小工具 ---------------------------------------------------------
    def _row(self, day, sector):
        conn = sqlite3.connect(self.db)
        try:
            return conn.execute(
                "SELECT rps20, mom5, mom20, crowd, crowd_pct, breadth, state,"
                " fwd1, fwd3, fwd5, amp_pct, params_json FROM sector_quadrant_obs"
                " WHERE day=? AND sector=?", (day, sector)).fetchone()
        finally:
            conn.close()

    @staticmethod
    def _fresh(**over):
        item = {"state": "offense", "rps20": 88.5, "crowd_pct": 61.0,
                "breadth": 0.72, "mom5": 0.041, "mom20": 0.093}
        item["crowd"] = 0.12
        item.update(over)
        return item

    # ---- ① 读取必须带日期上界 -------------------------------------------
    def test_load_reads_the_last_day_before_today_only(self):
        """今天的行是本节拍自己写的（只有三列），绝不能回灌当"已发布读数"。"""
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO sector_quadrant_obs(day, sector, rps20, state, breadth)"
                     " VALUES('20261205','银行', 55.0, 'latent', 0.51)")
        conn.execute("INSERT INTO sector_quadrant_obs(day, sector, rps20, state, breadth)"
                     " VALUES('20261208','银行', 88.5, 'offense', 0.72)")
        conn.commit()
        conn.close()
        # §SECTOR-FACTOR：既有签名已改为返回 (day, out)，把库补读数是哪一天一并带出
        # （供 `bake_sector_trend` 的缺省新鲜度闸用）。判据不变：只认昨收那一行。
        db_day, got = hr._load_sector_trend_from_db("20261208")
        self.assertEqual(db_day, "20261205", "必须读昨收那一行")
        self.assertIn("银行", got)
        self.assertEqual(got["银行"]["state"], "latent", "必须读昨收那一行")
        self.assertAlmostEqual(got["银行"]["rps20"], 55.0)

    def test_load_abstains_when_no_earlier_day_exists(self):
        """只有今天的行 ⇒ 没有"昨收"可用，返回空表（不拿今天冒充昨天）。"""
        conn = sqlite3.connect(self.db)
        conn.execute("INSERT INTO sector_quadrant_obs(day, sector, rps20, state, breadth)"
                     " VALUES('20261208','银行', 88.5, 'offense', 0.72)")
        conn.commit()
        conn.close()
        # §SECTOR-FACTOR：返回 (day, out)，只有今天的行 ⇒ day 空串、out 空表。
        db_day, got = hr._load_sector_trend_from_db("20261208")
        self.assertEqual(got, {})
        self.assertEqual(db_day, "")

    # ---- ② 合并方向：本轮恒优先 -----------------------------------------
    def test_fresh_reading_wins_over_carried_row(self):
        fresh = {"银行": self._fresh()}
        carried = {"银行": {"state": "retreat", "rps20": 1.0, "breadth": 0.1},
                   "券商": {"state": "latent", "rps20": 40.0, "breadth": 0.55}}
        merged = hr._merge_sector_trend(fresh, carried)
        self.assertEqual(merged["银行"]["state"], "offense")
        self.assertAlmostEqual(merged["银行"]["mom5"], 0.041,
                               msg="本轮算出来的动量必须保留")
        self.assertEqual(merged["券商"]["state"], "latent",
                         msg="本轮算不出的板块才用上日读数补")

    def test_merge_does_not_mutate_inputs(self):
        fresh = {"银行": self._fresh()}
        carried = {"券商": {"state": "latent", "rps20": 40.0}}
        hr._merge_sector_trend(fresh, carried)
        self.assertEqual(list(fresh.keys()), ["银行"])
        self.assertEqual(len(carried), 1)

    # ---- ③ 落表：重复烘焙不抹列 -----------------------------------------
    def test_rebake_keeps_the_momentum_columns(self):
        """同一天第二次烘焙（本节拍再算一次）不得把动量/拥挤度写成 NULL。"""
        hr._write_sector_obs("20261208", {"银行": self._fresh()}, PARAMS)
        first = self._row("20261208", "银行")
        self.assertIsNotNone(first[1], "第一次落表就该有 mom5")
        hr._write_sector_obs("20261208", {"银行": self._fresh()}, PARAMS)
        second = self._row("20261208", "银行")
        for idx, name in ((1, "mom5"), (2, "mom20"), (3, "crowd"), (4, "crowd_pct")):
            self.assertIsNotNone(second[idx], "%s 被重复烘焙写成 NULL" % name)
            self.assertAlmostEqual(second[idx], first[idx])

    def test_rebake_preserves_the_forward_backfill(self):
        """研究链回填的 fwd1/3/5 与 amp_pct 是衍生列，落表不得覆盖。"""
        hr._write_sector_obs("20261208", {"银行": self._fresh()}, PARAMS)
        conn = sqlite3.connect(self.db)
        conn.execute("UPDATE sector_quadrant_obs SET fwd1=0.012, fwd3=0.034,"
                     " fwd5=0.056, amp_pct=0.028 WHERE day='20261208' AND sector='银行'")
        conn.commit()
        conn.close()
        hr._write_sector_obs("20261208", {"银行": self._fresh(state="retreat")}, PARAMS)
        row = self._row("20261208", "银行")
        self.assertEqual(row[7:11], (0.012, 0.034, 0.056, 0.028))
        self.assertEqual(row[6], "retreat", "本节拍算出的 state 该更新")
        self.assertIn('"rps_strong": 70.0', row[11],
                      "params_json 必须跟着本次生效阈值刷新")

    def test_upsert_refreshes_readings_not_only_state(self):
        """第二次读数不同时必须真的更新（防止误写成 DO NOTHING）。"""
        hr._write_sector_obs("20261208", {"银行": self._fresh()}, PARAMS)
        hr._write_sector_obs("20261208",
                             {"银行": self._fresh(rps20=12.0, mom5=-0.02)}, PARAMS)
        row = self._row("20261208", "银行")
        self.assertAlmostEqual(row[0], 12.0)
        self.assertAlmostEqual(row[1], -0.02)

    # ---- ④ 计算腿：原始成交额占比也要带出来 ------------------------------
    def test_sector_trend_emits_raw_crowd_share(self):
        """crowd（原始占比）与 crowd_pct（分位）是两列，观测表两列都要有值。"""
        rows = [[0, 0, 10.0 * 1000.0, 0, 100.0] for _ in range(21)]
        precalc = {("60000%d" % i): {"bars_seq": {"scale": 1000.0, "rows": rows}}
                   for i in range(6)}
        sector_map = {("60000%d" % i): "银行" for i in range(6)}
        out = hr._sector_trend_of(precalc, sector_map, PARAMS)
        self.assertIn("银行", out)
        self.assertAlmostEqual(out["银行"]["crowd"], 1.0)
        self.assertIsNotNone(out["银行"]["crowd_pct"])
        self.assertIsNotNone(out["银行"]["mom5"])
        self.assertIsNotNone(out["银行"]["mom20"])


if __name__ == "__main__":
    unittest.main()
