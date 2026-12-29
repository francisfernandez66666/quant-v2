# -*- coding: utf-8 -*-
"""qmt_gateway/tests/test_trade_identity_reject.py — §REJECT 反例锁（2026-09-22 修复批，
LOW「trade_id 空且 order_id 空的回报拒收」）。

缺陷本体：两把身份锚皆空的成交回报旧样落库——
  · store._fill_is_duplicate 无 trade_id 且无 order_id 时恒判"非重放"→ 通道抖动一次
    多记一笔，持仓/盈亏全线污染且无从对账归因；
  · /settlement 装配出的行 order_id/serial 双空，Go 侧物理事实键退化成
    "f:@@side"（同向互相覆盖，见 §P0-1b 史）。
修法双防线：gateway._apply_trade 拒收回 400（HTTP/文件桥回报路径，与 §F5 Go 侧
order 回报缺 order_id 拒 400 同口径）；handler.on_trade 入库入口拒收返回 False
（mock/xt 直调路径）。本文件锁四态：皆空拒、只带 trade_id 收、只带 order_id 收、
seq→派发行可回填委托号者收（不误伤）。report_fields.json 契约字段集不变。
（English: §REJECT regression lock — fills with neither trade_id nor order_id are
refused at both the gateway report endpoint (400) and the handler ingest entry.）
"""
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from store import Store  # noqa: E402
from handler import ReportHandler  # noqa: E402
from gateway import Gateway  # noqa: E402

_ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))


def _new_store():
    fd, path = tempfile.mkstemp(suffix=".db")
    os.close(fd)
    os.unlink(path)
    return Store(path)


def _new_gw():
    fd, path = tempfile.mkstemp(suffix=".db")
    os.close(fd)
    os.unlink(path)
    cfg = {"listen": "127.0.0.1:0", "token": "t", "broker": "mock", "account": "M",
           "db": path, "report_url": "", "report_token": "", "user_id": ""}
    return Gateway(cfg)


def _fills_count(store):
    return store._conn.execute("SELECT COUNT(*) c FROM fills").fetchone()["c"]


class TestHandlerReject(unittest.TestCase):
    """第一道防线：handler.on_trade 入库入口拒收。"""

    def setUp(self):
        self.s = _new_store()
        self.h = ReportHandler(self.s, "http://seoul.invalid", "tok", user_id="u1")
        self.pushed = []
        self.h._push = self.pushed.append  # 拦截 outbox 入队，聚焦落库/拒收判定

    def _ev(self, **over):
        ev = {"code": "600519.SH", "side": "买入", "price": 10.0, "qty": 100,
              "amount": 1000.0, "traded_at": "2026-09-22T09:30:00+08:00",
              "signal_id": "S1", "trade_id": "", "order_id": ""}
        ev.update(over)
        return ev

    def test_both_empty_rejected(self):
        # 反例锁（旧缺陷复现点）：两锚皆空 → 拒收，不落 fills、不入 outbox。
        self.assertFalse(self.h.on_trade(self._ev()))
        self.assertEqual(_fills_count(self.s), 0)
        self.assertEqual(self.pushed, [])
        self.assertEqual(self.s.list_positions(), [])  # 持仓未被无身份成交污染

    def test_trade_id_only_accepted(self):
        self.assertTrue(self.h.on_trade(self._ev(trade_id="T-77")))
        self.assertEqual(_fills_count(self.s), 1)
        self.assertEqual(self.pushed[0]["trade_id"], "T-77")

    def test_order_id_only_accepted(self):
        self.assertTrue(self.h.on_trade(self._ev(order_id="O-77")))
        self.assertEqual(_fills_count(self.s), 1)

    def test_whitespace_only_counts_as_empty(self):
        # "  " 视同空串：不允许用空白字符绕过身份锚校验
        self.assertFalse(self.h.on_trade(self._ev(trade_id="  ", order_id=None)))
        self.assertEqual(_fills_count(self.s), 0)


class TestGatewayApplyTradeReject(unittest.TestCase):
    """第二道防线：/dispatch/result 桥回报路径 400 拒收。"""

    def test_both_empty_400(self):
        gw = _new_gw()
        code, resp = gw._do_dispatch_result({
            "type": "trade", "code": "600519.SH", "side": "买入",
            "price": 10.0, "qty": 100, "amount": 1000.0,
        })
        self.assertEqual(code, 400)
        self.assertFalse(resp["ok"])
        self.assertIn("trade_id", resp["err"])
        self.assertEqual(_fills_count(gw.store), 0)

    def test_order_id_present_200(self):
        gw = _new_gw()
        code, resp = gw._do_dispatch_result({
            "type": "trade", "order_id": "EXC-9", "code": "600519.SH", "side": "买入",
            "price": 10.0, "qty": 100, "amount": 1000.0,
        })
        self.assertEqual(code, 200, resp)
        self.assertEqual(_fills_count(gw.store), 1)

    def test_seq_backfills_dispatch_row_order_id(self):
        """不误伤：回报只带 seq，但派发行已回填交易所委托号 → 身份锚存在 → 受理。"""
        gw = _new_gw()
        seq = gw.store.dispatch_enqueue_order(
            {"signal_id": "S-BF", "code": "600519.SH", "side": "买入",
             "price_type": "limit", "price": 10.0, "qty": 100, "strategy": "t"})
        # 模拟下单结算：派发行拿到真实交易所委托号
        gw.store.dispatch_set_result(seq, {"ok": True, "order_id": "EXC-BF", "err": ""})
        code, resp = gw._do_dispatch_result({
            "type": "trade", "seq": seq, "code": "600519.SH", "side": "买入",
            "price": 10.0, "qty": 100, "amount": 1000.0,  # 无 order_id/trade_id
        })
        self.assertEqual(code, 200, resp)
        self.assertEqual(_fills_count(gw.store), 1)
        row = gw.store._conn.execute("SELECT order_id FROM fills").fetchone()
        self.assertEqual(row["order_id"], "EXC-BF")


class TestReportFieldsContractIntact(unittest.TestCase):
    """§REJECT 只收紧"两键皆空"非法组合，report_fields.json 契约字段集不得**无意**变动
    （F2 golden 三方锁的网关侧一极）。§M4（2026-09-22 PM 批）系有意的契约修复：
    created_at/name/trade_id 三条网关一直在发、Go 信封却没接的"丢腿"补上 tag 后并入金标，
    双向锁见 tests/test_report_contract.py 与 internal/server/report_contract_test.go。
    §DYN-SIZE-v3（2026-10-23 批）同为有意新增：synced/data_ts 两条会话新鲜度腿
    （桥侧 account/positions 上报、Go qmtReportFreshness 消费），语义见方案 §8.7。"""

    def test_contract_sets_unchanged(self):
        with open(os.path.join(_ROOT, "qmt_gateway", "contract", "report_fields.json"),
                  encoding="utf-8") as f:
            c = json.load(f)
        # §SIDE-AUTH-2（2026-09-23 夜间批）系有意的契约新增：side_unverified（trade 专用，
        # 未命中派发行/派发行为空方向时的成交标记）——随契约变更同步更新本硬编码集，
        # 先例见 §M4 三条补腿。§DYN-SIZE-v3 再补 synced/data_ts（会话新鲜度）。
        # §EXT-BRAIN-UP（2026-11-05 外脑上行腿批）再补 strategy_version：本地普通进程
        # （report_uplink.py）heartbeat 携带的已安装内置策略版本——同为**有意**契约新增。
        # §CARRIER-SHADOW（2026-11-05 影子对照批）再补 shadow：载体影子判定那一批行进信封的
        # 一枚数组键（行内字段面另有 golden 的 shadow_row_fields / shadow_row_emitted_fields
        # 两面盯着，见 tests/test_report_contract.py）——同样是有意新增，不是漂移。
        # §C3（2026-11-13 实盘六问题批）再补 skips：上行观测诊断事件（type=diagnostic）
        # 携带的「本轮跳过清单」——读数缺失不再云端静默，Go 只留痕不落账。有意新增。
        # §TRADE-LEDGER（2026-11-13）再补 remark：委托备注随成交/委托行上行——载体自闭环
        # 的唯一战法归因源（Go 反解短码补 signal_id）。有意新增。
        # §BOX-HEARTBEAT（2026-11-23）再补 client_proc / strategy_log_at / strategy_log_age_sec：
        # 心跳携带的 XtItClient 三态与最近策略日志 mtime/年龄（前端"QMT 开没开"那条读数）。
        # 日志缺失时后两键按事实缺席（omitempty），契约面只登记"可能出现的并集"。有意新增。
        # §SIGNAL-ATTRIBUTION（2026-12-03）再补 signal_price：载体备注回传的决策价随成交/委托
        # 行上行（§294 ⑨ 同时锁 consumed_by_event 与 uplink 发出集）；缺键=未回传，由云端推导。
        # §MINUTE-K-BOX（2026-12-22 P4）再补 rows / scale：盒端分钟 K 上行事件（type=minute_bars）
        # 携带 scale 与每票 bars 数组 rows——有意新增，不是漂移。
        # §DAILY-BARS-BOX（2026-12-28）再补 basis / volume_unit / source：盒端日线上行事件
        # （type=daily_bars）与其他上行腿共用的口径字段（front/share/qmt|hithink）——有意新增。
        # §PROTECTIVE-WATERLINE（2026-12-29）再补 counts / dropped / more / protective_rows / version：
        # 盒端独立持仓保护通道的 protective_diag 上行事件字段——有意新增，不是漂移。
        self.assertEqual(
            sorted(c["report_event_fields"]),
            sorted(["amount", "asset", "at", "basis", "broker", "client_proc", "code", "confirm_state",
                    "cost", "counts", "created_at", "data_ts", "day", "day_high", "day_low",
                    "dropped", "fee", "from", "last", "line_sl", "line_tp", "more", "name",
                    "order_id", "positions", "price", "price_source", "protective_rows", "qty",
                    "reason", "remark", "rows", "scale", "shadow", "side",
                    "side_unverified", "signal_id", "signal_price", "skips", "snapshot",
                    "source", "stamp_tax", "status", "strategy_log_age_sec", "strategy_log_at",
                    "strategy_version", "synced", "trade_id", "traded_at", "ts", "type",
                    "user_id", "version", "volume_unit", "vwap"]))
        self.assertIn("order_id", c["consumed_by_event"]["trade"])  # 身份锚语义保持


if __name__ == "__main__":
    unittest.main()
