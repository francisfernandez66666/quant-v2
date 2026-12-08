# -*- coding: utf-8 -*-
"""§HUANGTAI P3/P4（2026-12-07）上行侧重建证据与 10s 观测行为腿。

钉四件事（全部不依赖记忆/文档自述，直接跑真代码）：
  1. 影子账走 reconstruct 后，journal_missing 不再阻断；只有柜台能证实的行才发，
     每行 sizing_note 带 source=reconstructed；空导出记 reconstruct_no_rows。
  2. trade 事件哈希排除 at/data_ts（Deal CSV 每 10s mtime 变化不再重发）。
  3. holdings_watch 只从成交派生；没有成交一个事件都不发（不发≠空发）。
  4. --types 只保留 T10 两类，fills 不混进热任务。
"""
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import report_uplink as up

FIXED_NOW = 1793772000.0


# 测试夹具：把临时根目录按盒上目录形状铺好（exports 子目录 + 固定钟点）。
# English: fixture that lays out the temp root like the box directory tree.
class _Fixture:
    def __init__(self, root):
        self.root = root
        self.exports = os.path.join(root, "exports")
        os.makedirs(self.exports, exist_ok=True)
        self.params_path = os.path.join(root, "local_executor_params.json")
        day = up._day_beijing(FIXED_NOW)
        with open(self.params_path, "w", encoding="utf-8") as fh:
            json.dump({"params": {
                "signal_codes": {"take_profit": "TP", "take_profit_clear": "TT",
                                 "factor_composite": "FC"},
                "stop_loss_ratio": 0.93,
                "tp_plan": {day: {"000995": {"cost": 16.6934375, "peak": 17.3,
                                             "tp_pct": 4.0, "open_price": 16.7184}}},
            }}, fh)
        self.config_path = os.path.join(root, "config.xt.json")
        with open(self.config_path, "w", encoding="utf-8") as fh:
            json.dump({
                "token": "FAKE-TOKEN", "user_id": "u_test",
                "report_url": "http://127.0.0.1:1",
                "uplink_export_roots": [self.exports],
                "uplink_executor_file": os.path.join(root, "local_executor.py"),
                "uplink_params_file": self.params_path,
                "uplink_state_dir": root,
                "uplink_shadow_mode": "reconstruct",
            }, fh)
        self._write("委托.csv",
                    "代码,委托号,委托状态,买卖标志,价格,数量,时间,投资备注\n"
                    "000995,7701,已成,卖出,16.53,1000,2026-11-04 09:35:35,"
                    "v2218-p1653-linstrument-rbelow_cost-TP000995\n")
        self._write("成交.csv",
                    "代码,委托号,买卖标志,成交均价,成交数量,成交金额,成交时间,成交编号,投资备注\n"
                    "000995,7701,卖出,16.53,1000,16530.0,2026-11-04 09:35:35,T9001,"
                    "v2218-p1653-linstrument-rbelow_cost-TP000995\n")
        self._write("持仓.csv", "代码,名称,数量,可用数量,成本价\n000995,皇台酒业,3000,3000,16.6934375\n")

    def _write(self, name, body):
        with open(os.path.join(self.exports, name), "w", encoding="utf-8") as fh:
            fh.write(body)

    def uplink(self):
        return up.ReportUplink(self.config_path, now_fn=lambda: FIXED_NOW,
                               opener=lambda *_a: 200)


class TestTradeEventHashExcludesWallClock(unittest.TestCase):
    def test_same_trade_different_mtime_same_hash(self):
        base = {"type": "trade", "code": "000995.SZ", "trade_id": "T9001",
                "at": "2026-12-07T09:35:35+08:00", "data_ts": "2026-12-07T09:35:35+08:00"}
        later = dict(base, at="2026-12-07T09:35:45+08:00",
                     data_ts="2026-12-07T09:35:45+08:00")
        self.assertEqual(up._event_hash(base), up._event_hash(later))

    def test_contract_change_still_changes_hash(self):
        a = {"type": "trade", "code": "000995.SZ", "trade_id": "T9001", "at": "t1"}
        b = dict(a, trade_id="T9002", at="t2")
        self.assertNotEqual(up._event_hash(a), up._event_hash(b))


class TestReconstructedShadowEvidence(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.fx = _Fixture(self.tmp.name)

    def tearDown(self):
        self.tmp.cleanup()

    def test_reconstructed_rows_carry_evidence_and_no_journal_missing(self):
        events = self.fx.uplink().build_events()
        shadows = [e for e in events if e.get("type") == "carrier_shadow"]
        self.assertEqual(len(shadows), 1)
        rows = shadows[0]["shadow"]
        self.assertEqual(len(rows), 1)  # 同一 short_code 每批只发一行
        row = rows[0]
        self.assertEqual(row["short_code"], "TP000995")
        self.assertEqual(row["kind"], "take_profit")
        self.assertEqual(row["ts_code"], "000995.SZ")
        self.assertIn("source=reconstructed", row["sizing_note"])
        self.assertIn("reason=below_cost", row["sizing_note"])
        self.assertIn("limit_src=instrument", row["sizing_note"])
        self.assertIn("cost_gate=below_cost", row["sizing_note"])
        reasons = [s["reason"] for s in self.fx.uplink().skips]
        self.assertFalse(any("journal_missing" in r for r in reasons))

    def test_empty_exports_record_reconstruct_no_rows(self):
        for name in ("委托.csv", "成交.csv"):
            os.remove(os.path.join(self.fx.exports, name))
        u = self.fx.uplink()
        events = u.build_events(types=("carrier_shadow",))
        self.assertEqual([e for e in events if e.get("type") == "carrier_shadow"], [])
        self.assertIn("reconstruct_no_rows", [s["reason"] for s in u.skips])


class TestHoldingsWatchEvidence(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.fx = _Fixture(self.tmp.name)

    def tearDown(self):
        self.tmp.cleanup()

    def test_fill_derived_rows_only(self):
        events = self.fx.uplink().build_events(types=("holdings_watch",))
        watches = [e for e in events if e.get("type") == "holdings_watch"]
        self.assertEqual(len(watches), 1)
        row = watches[0]
        self.assertEqual(row["code"], "000995.SZ")
        self.assertEqual(row["price_source"], "fill")
        self.assertEqual(row["last"], 16.53)
        self.assertEqual(row["cost"], 16.6934375)
        self.assertEqual(row["line_tp"], 16.608)    # 17.3 × (1−4%)
        self.assertEqual(row["line_sl"], 15.5481)   # 16.7184 × 0.93
        self.assertEqual(row["vwap"], 0.0)        # 0=未取到，不是"均价为 0"
        self.assertEqual(row["day_high"], 0.0)

    def test_types_filter_excludes_fills_and_diagnostic(self):
        events = self.fx.uplink().build_events(types=up.HOT_TYPES)
        kinds = sorted({e.get("type") for e in events})
        self.assertEqual(kinds, ["carrier_shadow", "holdings_watch"])
        self.assertFalse(any(e.get("type") == "trade" for e in events))

    def test_no_fills_no_watch_event(self):
        os.remove(os.path.join(self.fx.exports, "成交.csv"))
        u = self.fx.uplink()
        events = u.build_events(types=("holdings_watch",))
        self.assertEqual([e for e in events if e.get("type") == "holdings_watch"], [])
        self.assertIn("file_not_found", [s["reason"] for s in u.skips])


if __name__ == "__main__":
    unittest.main()
