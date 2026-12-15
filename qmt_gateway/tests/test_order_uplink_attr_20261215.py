# -*- coding: utf-8 -*-
"""test_order_uplink_attr_20261215.py — §ORDER-ATTR 委托上传字段/去重/拒收回归锁（2026-12-15）。

覆盖方案 §5.2 的委托上传断言：
  * order 事件键集 == golden.report_uplink_emitted_fields.order（14 键，含 signal_price）；
  * signal_price 从备注 p<price*100> 段反解（正常 / 无段 / 畸形）；
  * _event_hash 对 order 剥 at、保留 created_at 与 status（同内容不重发、状态变化发新帧）；
  * created_at 缺失回退 stamp 的边界（mtime 变则哈希变）；
  * 缺 order_id / 业务行 / 坏码三条拒收口径不变；
  * D-8：signal_price_exact_enabled 与 build_remark 的 p 段联动。
"""
import importlib.util
import json
import os
import sys
import tempfile
import unittest

_TESTS_DIR = os.path.dirname(os.path.abspath(__file__))
_ROOT = os.path.dirname(os.path.dirname(_TESTS_DIR))
sys.path.insert(0, os.path.join(_ROOT, "qmt_gateway"))

import report_uplink as up  # noqa: E402

GOLDEN_PATH = os.path.join(_ROOT, "qmt_gateway", "contract", "report_fields.json")
FIXED_NOW = 1793772000.0


def _load_golden():
    with open(GOLDEN_PATH, encoding="utf-8") as fh:
        return json.load(fh)


class _OkOpener:
    def __init__(self):
        self.calls = []

    def __call__(self, url, token, body):
        self.calls.append((url, token, json.loads(body.decode("utf-8"))))
        return 200


class _OrderFixture:
    """最小导出夹具：委托 CSV + 其它三类占位，便于跑 run_once(types=("order",))。"""

    def __init__(self, tmp, orders_body):
        self.tmp = tmp
        self.export_dir = os.path.join(tmp, "exports")
        os.makedirs(self.export_dir, exist_ok=True)
        self._write("委托.csv", orders_body)
        self._write("持仓.csv", "代码,名称,数量,可用数量\n600519,贵州茅台,100,100\n")
        self._write("资产.csv", "总资产,可用资金,证券市值\n100000.0,40000.0,60000.0\n")
        self._write("成交.csv", "代码,委托号,买卖标志,成交均价,成交数量,成交金额,成交时间,成交编号,投资备注\n")
        self.config_path = os.path.join(tmp, "config.xt.json")
        with open(self.config_path, "w", encoding="utf-8") as fh:
            json.dump({
                "token": "FAKE-TOKEN-0123456789",
                "user_id": "u_leg01",
                "report_url": "http://127.0.0.1:1",
                "uplink_export_roots": [self.export_dir],
                "uplink_state_dir": tmp,
                "uplink_shadow_mode": "legacy_sqlite",
                "uplink_shadow_db": os.path.join(tmp, "missing_shadow.db"),
            }, fh)

    def _write(self, name, body):
        with open(os.path.join(self.export_dir, name), "w", encoding="utf-8") as fh:
            fh.write(body)

    def uplink(self, opener):
        return up.ReportUplink(self.config_path, now_fn=lambda: FIXED_NOW, opener=opener)


class TestOrderSignalPriceAndKeys(unittest.TestCase):
    def test_keys_match_golden_and_signal_price_parsed(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        body = ("代码,委托号,委托状态,买卖标志,价格,数量,时间,投资备注\n"
                "600519,7701,已报,买入,10.0,100,2026-12-15 09:31:00,v24-p1234-D600519\n"
                "000001,7702,已成,卖出,8.5,200,2026-12-15 10:02:00,v24-D000001\n"
                "600000,7703,已报,买入,9.0,100,2026-12-15 10:03:00,v24-p12x4-D600000\n")
        fx = _OrderFixture(tmp.name, body)
        u = fx.uplink(_OkOpener())
        events = u._build_order_events()
        self.assertEqual(len(events), 3)
        golden = _load_golden()
        want = set(golden["report_uplink_emitted_fields"]["order"])
        for e in events:
            self.assertEqual(set(e.keys()), want, "order 事件键集必须与 golden 逐字一致")
        self.assertEqual(events[0]["remark"], "v24-p1234-D600519")
        self.assertEqual(events[0]["signal_price"], 12.34)
        self.assertEqual(events[1]["signal_price"], 0.0, "备注无 p 段 ⇒ 0.0")
        self.assertEqual(events[2]["signal_price"], 0.0, "p 段畸形 ⇒ 0.0（不抛）")

    def test_rejection_rules_unchanged(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        body = ("代码,委托号,委托状态,买卖标志,价格,数量,时间,投资备注\n"
                "600519,7701,已报,买入,10.0,100,2026-12-15 09:31:00,v24-D600519\n"
                "754163,7702,已报,申购,10.0,100,2026-12-15 09:32:00,\n"
                "BADCODE,7703,已报,买入,10.0,100,2026-12-15 09:33:00,\n"
                "600000,,已报,买入,10.0,100,2026-12-15 09:34:00,\n")
        fx = _OrderFixture(tmp.name, body)
        u = fx.uplink(_OkOpener())
        events = u._build_order_events()
        self.assertEqual(len(events), 1, "只应保留合法股票委托行")
        self.assertEqual(events[0]["order_id"], "7701")
        reasons = [s["reason"] for s in u.skips]
        self.assertTrue(any(r.startswith("subscription_row") for r in reasons), reasons)
        self.assertTrue(any(r.startswith("bad_code_row") for r in reasons), reasons)
        self.assertIn("row_without_order_id", reasons)


class TestOrderEventHash(unittest.TestCase):
    def _ev(self, **kw):
        base = {
            "type": "order", "user_id": "u", "order_id": "7701", "code": "600519.SH",
            "side": "买入", "status": "已报", "price": 10.0, "qty": 100,
            "signal_id": "", "reason": "", "remark": "v24-p1000-D600519",
            "signal_price": 10.0, "created_at": "2026-12-15 09:31:00",
            "at": "2026-12-15T09:31:00+08:00",
        }
        base.update(kw)
        return base

    def test_at_is_ignored_created_at_and_status_kept(self):
        h0 = up._event_hash(self._ev())
        self.assertEqual(up._event_hash(self._ev(at="2026-12-15T09:32:00+08:00")), h0,
                         "at（导出 mtime）变化不得改变哈希")
        self.assertNotEqual(up._event_hash(self._ev(created_at="2026-12-15 09:32:00")), h0,
                            "created_at 必须保留在哈希里（不同委托不能折叠）")
        self.assertNotEqual(up._event_hash(self._ev(status="已成")), h0,
                            "状态变化必须产生新哈希（已报→已成 照常上报）")

    def test_dedup_twice_and_status_change_reports_again(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        header = "代码,委托号,委托状态,买卖标志,价格,数量,时间,投资备注\n"
        fx = _OrderFixture(tmp.name, header +
                           "600519,7701,已报,买入,10.0,100,2026-12-15 09:31:00,v24-p1000-D600519\n")
        opener = _OkOpener()
        u = fx.uplink(opener)
        r1 = u.run_once(types=("order",))
        self.assertEqual(r1["sent"], 1)
        # 同一份导出（at 随 mtime 变，这里显式改 mtime 模拟每轮刷新）⇒ 第二次只发一次
        os.utime(os.path.join(fx.export_dir, "委托.csv"), (FIXED_NOW + 10, FIXED_NOW + 10))
        r2 = u.run_once(types=("order",))
        self.assertEqual(r2["sent"], 0, "同一委托状态未变不得重发")
        self.assertGreaterEqual(r2["skipped_dupe"], 1)
        # 状态变化 已报→已成 ⇒ 必须发第二帧
        fx._write("委托.csv", header +
                  "600519,7701,已成,买入,10.0,100,2026-12-15 09:31:00,v24-p1000-D600519\n")
        os.utime(os.path.join(fx.export_dir, "委托.csv"), (FIXED_NOW + 20, FIXED_NOW + 20))
        r3 = u.run_once(types=("order",))
        self.assertEqual(r3["sent"], 1, "状态变化必须再发一帧")
        orders = [c[2] for c in opener.calls if c[2].get("type") == "order"]
        self.assertEqual([o["status"] for o in orders], ["已报", "已成"])

    def test_missing_time_falls_back_to_stamp_boundary(self):
        """缺 time 列的行 created_at=stamp，mtime 变则哈希仍会变（已知边界）。"""
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        header = "代码,委托号,委托状态,买卖标志,价格,数量,投资备注\n"
        fx = _OrderFixture(tmp.name, header + "600519,7701,已报,买入,10.0,100,v24-p1000-D600519\n")
        u = fx.uplink(_OkOpener())
        ev1 = u._build_order_events()[0]
        os.utime(os.path.join(fx.export_dir, "委托.csv"), (FIXED_NOW + 100, FIXED_NOW + 100))
        u2 = fx.uplink(_OkOpener())
        ev2 = u2._build_order_events()[0]
        self.assertNotEqual(ev1["created_at"], ev2["created_at"])
        self.assertNotEqual(up._event_hash(ev1), up._event_hash(ev2))


class TestBuildRemarkSignalPrice(unittest.TestCase):
    def test_exact_enabled_adds_p_segment_and_disabled_omits(self):
        spec = importlib.util.spec_from_file_location(
            "local_executor_remark_test", os.path.join(_ROOT, "qmt_gateway", "local_executor.py"))
        le = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(le)
        self.assertIs(le.PARAMS.get("signal_price_exact_enabled"), True)
        remark_on = le.build_remark("D600519", sig_price=12.34)
        self.assertEqual(up._remark_sig_price(remark_on), 12.34)
        # 关闭态（调用方按开关传 None）⇒ 备注无 p 段 ⇒ 委托信号价 0.0（预期，不是缺陷）
        remark_off = le.build_remark("D600519", sig_price=None)
        self.assertEqual(up._remark_sig_price(remark_off), 0.0)
        # 短码仍在末段（幂等键口径不被 p 段破坏）
        self.assertEqual(remark_on.rsplit("-", 1)[-1], "D600519")


if __name__ == "__main__":
    unittest.main()
