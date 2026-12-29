# -*- coding: utf-8 -*-
"""qmt_gateway/tests/test_report_contract.py — §M4（2026-09-22 PM 批）回报契约双向锁（网关侧）。

背景：report_fields.json 此前只有 Go 一侧的反射面（qmtReportEvent 的 JSON tag），
于是"网关发了、Go 没接"这类**丢腿**在两侧测试里都是绿的——实录：
trade 回报常年携带 `trade_id`（券商唯一成交编号）与 `name`（证券名称），
Go 信封没有这两个 tag → encoding/json 静默丢弃，成交判重只剩
(order_id,traded_at,price,qty) 复合键（同委托同秒同价同量的第二笔真实部成会被误判为重放丢单），
持仓名称建仓回填恒为空；order 回报的 `created_at` 同样被丢，委托行 created_at 记成了回报时刻。

本文件把 golden 的 `gateway_emitted_fields` 钉成**发出侧**的 golden：
  ① 每条回报实际入 outbox 的载荷键集 == golden 声明（网关加字段不登记 golden 即红）；
  ② 发出键集必须全部落在 golden 的 `report_event_fields`（Go 信封反射集）内
     ——Go 不接的字段禁止存在（要么接、要么显式删掉发送），杜绝再次出现静默丢腿。
English: emit-side golden — every key the gateway puts on the wire must be declared in the
Go envelope's reflected field set, so an untagged (silently dropped) leg can never come back.
"""
import json
import os
import sys
import tempfile
import types
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from store import Store  # noqa: E402
import handler as handler_mod  # noqa: E402
from handler import ReportHandler  # noqa: E402
from gateway import Gateway  # noqa: E402
from broker import XtBroker  # noqa: E402

_ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
GOLDEN_PATH = os.path.join(_ROOT, "qmt_gateway", "contract", "report_fields.json")
# §0925EVE-W2-A1（2026-09-26 批）持仓对账「真行采样」文件——本契约锁的输入源不再是手喂合成行。
SAMPLE_PATH = os.path.join(_ROOT, "qmt_gateway", "contract", "positions_sample.json")


def _load_positions_sample():
    """读取真行采样（rows 至少一行）。样例形态=broker.py 真实 emit 键集，见文件 _meta 诚实口径。"""
    with open(SAMPLE_PATH, encoding="utf-8") as f:
        doc = json.load(f)
    rows = doc.get("rows") or []
    assert rows, "positions_sample.json 无样例行——契约真行采样锁禁止空输入"
    return rows


def _xt_broker_emit_keys():
    """跑 XtBroker.query_positions 真实映射代码路径（假 trader 注入假持仓对象），
    返回一行的真实 emit 键集。用于钉『样例键集 == 网关真实产出键集』——
    旧契约测试的失守形态正是合成行与 emit 路径无关，加腿（can_use_qty）两侧都是绿。
    """
    b = XtBroker.__new__(XtBroker)  # 绕开真实 connect，仅走映射段（同 test_channel_position_fields 先例）
    b._connected = True
    b._acc = "A1"
    pos = types.SimpleNamespace(stock_code="600000.SH", stock_name="浦发银行", volume=500,
                                can_use_volume=300, open_price=10.6, market_value=5300.0)
    b._trader = types.SimpleNamespace(query_stock_positions=lambda acc: [pos])
    return set(b.query_positions()[0].keys())


def _new_store():
    fd, path = tempfile.mkstemp(suffix=".db")
    os.close(fd)
    os.unlink(path)
    return Store(path)


def _capturing_handler(user_id="u1"):
    """回报处理器 + 载荷收集器：_push 走真实代码路径（含 user_id 注入），
    只把 outbox 落库换成内存收集，避免依赖发送线程。"""
    s = _new_store()
    h = ReportHandler(s, "http://seoul.invalid/api/qmt/report", "tok", user_id=user_id)
    pushed = []
    s.outbox_enqueue = lambda payload: (pushed.append(payload), 1)[1]
    s.outbox_trim = lambda n: 0
    s.outbox_count = lambda: 0
    return h, pushed


class _FakeTrade:
    order_id = "GW-1"
    trade_id = "T-9001"
    stock_code = "600519.SH"
    stock_name = "贵州茅台"
    traded_price = 10.0
    traded_volume = 100
    traded_amount = 1000.0
    order_type = 23
    strategy_name = "S-M4"


class _FakeOrder(_FakeTrade):
    order_status = 50
    order_volume = 100
    price = 10.0


def _bridge_trade_payload():
    """queued 通道（文件/HTTP 桥回报）经 gateway._do_dispatch_result 转发到上报队列的载荷。

    xt 直连通道的 trade 回报不带 stamp_tax（xtquant 成交对象无该字段可取），
    桥的 DEAL 行尽力带——所以 golden 的 trade 发出集是**两条通道的并集**。
    English: the golden trade set is the union of both channels; the xt path carries no
    stamp_tax while the bridge DEAL row does.
    """
    fd, path = tempfile.mkstemp(suffix=".db")
    os.close(fd)
    os.unlink(path)
    cfg = {"listen": "127.0.0.1:0", "token": "t", "broker": "mock", "account": "M",
           "db": path, "report_url": "", "report_token": "", "user_id": "u1"}
    gw = Gateway(cfg)
    gw.handler.report_url = "http://seoul.invalid/api/qmt/report"
    pushed = []
    gw.handler.store.outbox_enqueue = lambda p: (pushed.append(p), 1)[1]
    gw.handler.store.outbox_trim = lambda n: 0
    gw.handler.store.outbox_count = lambda: 0
    code, _resp = gw._do_dispatch_result({
        "type": "trade", "seq": "S-M4", "order_id": "GW-M4", "trade_id": "T-M4",
        "name": "贵州茅台", "code": "600519.SH", "side": "买入",
        "price": 10.0, "qty": 100, "amount": 1000.0,
        "traded_at": "2026-09-22T09:35:00+08:00", "signal_id": "S-M4",
    })
    assert code == 200, "桥成交回报转发失败: %s" % code
    assert pushed, "桥成交回报未进入上报队列"
    return pushed[-1]


class TestGatewayEmitsMatchGolden(unittest.TestCase):
    """① 实际发出键集 == golden.gateway_emitted_fields（逐事件类型）。"""

    @classmethod
    def setUpClass(cls):
        with open(GOLDEN_PATH, encoding="utf-8") as f:
            cls.golden = json.load(f)
        # 断线回报只在连续竞价时段上报（非交易时段静默是 §MIGRATION 设计），
        # 本契约锁关心的是"发出时带了哪些字段"，故把时段判定钉成 True 去掉时钟依赖。
        cls._real_session = handler_mod.is_active_trading_session
        handler_mod.is_active_trading_session = lambda *a, **k: True

    @classmethod
    def tearDownClass(cls):
        handler_mod.is_active_trading_session = cls._real_session

    def _emit_and_capture(self, h, pushed, fn, *args, **kwargs):
        """调用上报回调并取最后一条载荷；kwargs 透传（§DYN-SIZE-v3 起 synced/data_ts 走关键字）。"""
        del pushed[:]
        fn(*args, **kwargs)
        self.assertTrue(pushed, "未捕获到任何上报载荷：%s" % fn)
        return pushed[-1]

    def test_trade_legs(self):
        h, pushed = _capturing_handler()
        xt = self._emit_and_capture(h, pushed, h.on_stock_trade, _FakeTrade())
        # 丢腿本体：这三条必须在载荷里（Go 侧同名 tag 由 ② 与 Go 测试共同保证）
        self.assertEqual(xt["trade_id"], "T-9001")
        self.assertEqual(xt["name"], "贵州茅台")
        # §SIDE-AUTH-2：桥路径未命中派发行时带 side_unverified=true（并集来源）；
        # 命中派发行的回报与旧契约一样**不带该键**。
        bridge = _bridge_trade_payload()
        self.assertIs(bridge.get("side_unverified"), True,
                      "§SIDE-AUTH-2 未命中派发行的桥成交必须带 side_unverified")
        union = set(xt.keys()) | set(bridge.keys())
        self.assertEqual(sorted(union), sorted(self.golden["gateway_emitted_fields"]["trade"]),
                         "trade 两通道并集与 golden 不一致")

    def test_order_legs(self):
        h, pushed = _capturing_handler()
        payload = self._emit_and_capture(h, pushed, h.on_stock_order, _FakeOrder())
        self.assertEqual(sorted(payload.keys()), sorted(self.golden["gateway_emitted_fields"]["order"]))
        self.assertIn("created_at", payload)  # §M4：Go 旧信封缺这条，委托创建时间被记成回报时刻

    def test_positions_account_disconnect_heartbeat_broker(self):
        """§DYN-SIZE-v3：positions/account 的 synced/data_ts 两条新腿进 golden 并真被发出。

        改前形态：这两个事件只按"最小载荷"调用（不带 synced/data_ts），于是网关
        gateway.py 周期推送实际带上的两条腿从未进入断言——桥加了腿而契约两侧全绿。
        改后按 gateway.py 真实周期路径传参（synced=True + data_ts），并逐条断言腿在位。
        English: the positions/account legs are now exercised the way gateway.py really pushes
        them (synced + data_ts), so dropping either leg fails here.
        """
        h, pushed = _capturing_handler()
        data_ts = "2026-10-23T09:30:00+08:00"
        cases = [
            ("positions", h.on_positions, ([{"ts_code": "600519.SH", "name": "贵州茅台", "qty": 100,
                                             "cost_price": 10.0, "amount": 1000.0,
                                             "highest_price": 10.0, "updated_at": "2026-09-22T09:30:00+08:00"}],),
             {"synced": True, "data_ts": data_ts}),
            ("account", h.on_account, ({"cash": 1000.0, "frozen_cash": 0.0,
                                        "total_asset": 2000.0, "market_value": 1000.0},),
             {"synced": True, "data_ts": data_ts}),
            ("disconnect", h.on_disconnected, (), {}),
        ]
        for name, fn, args, kwargs in cases:
            payload = self._emit_and_capture(h, pushed, fn, *args, **kwargs)
            self.assertEqual(sorted(payload.keys()), sorted(self.golden["gateway_emitted_fields"][name]),
                             "事件 %s 发出键集与 golden 不一致" % name)
        # 新腿在位断言（防"golden 登记了但代码没发"的假腿）。
        pos = self._emit_and_capture(h, pushed, h.on_positions,
                                     [{"ts_code": "600519.SH", "name": "贵州茅台", "qty": 100}],
                                     synced=True, data_ts=data_ts)
        self.assertIs(pos["synced"], True, "§DYN-SIZE-v3 positions 必须带 synced")
        self.assertEqual(pos["data_ts"], data_ts, "§DYN-SIZE-v3 positions 必须带 data_ts")
        acc = self._emit_and_capture(h, pushed, h.on_account, {"cash": 1.0},
                                     synced=False, data_ts=data_ts)
        self.assertIs(acc["synced"], False, "§DYN-SIZE-v3 未同步会话必须上报 synced=false")
        self.assertEqual(acc["data_ts"], data_ts, "§DYN-SIZE-v3 account 必须带 data_ts")
        hb = {"type": "heartbeat", "user_id": h.user_id}
        self.assertEqual(sorted(hb.keys()), sorted(self.golden["gateway_emitted_fields"]["heartbeat"]))
        br = {"type": "broker", "broker": "queued", "from": "xt", "at": "2026-09-22T09:30:00+08:00",
              "user_id": h.user_id}
        self.assertEqual(sorted(br.keys()), sorted(self.golden["gateway_emitted_fields"]["broker"]))

    def test_positions_row_legs(self):
        """§0925EVE-W2-A1 真行采样锁（改前形态：本测试手喂 7 键合成行——测的是契约文件
        自己，网关每行实发的 can_use_qty/open_price 从未进入断言，断腿两侧全绿）。
        改后：消费 contract/positions_sample.json 的采样真行（形态=broker.py 真实产出键集），
        经 handler.on_positions **真实上报路径**入 outbox（该路径会为每行追加 user_id），
        断言上线行键集合 == golden.positions_row_emitted_fields **双向等值**
        （发出而未登记 → 红；登记而未发出 → 也红），并 ⊆ Go RealPosition 反射集。
        English: §A1 — the positions-row contract leg now consumes the sampled real broker row
        through the real on_positions path and asserts emitted keys == golden both ways.
        """
        h, pushed = _capturing_handler()
        rows = [dict(r) for r in _load_positions_sample()]
        payload = self._emit_and_capture(h, pushed, h.on_positions, rows)
        for i, row in enumerate(payload["positions"]):
            emitted = set(row.keys())
            self.assertEqual(
                emitted, set(self.golden["positions_row_emitted_fields"]),
                "第 %d 行采样上线键集与 golden 双向不等（多=%s 少=%s）——新键必须先进 golden，"
                "登记键必须真实发出（登记但停发=假腿，同样要修）" % (
                    i,
                    sorted(emitted - set(self.golden["positions_row_emitted_fields"])),
                    sorted(set(self.golden["positions_row_emitted_fields"]) - emitted)))
        self.assertTrue(emitted <= set(self.golden["positions_row_fields"]),
                        "对账行发出了 Go 不认的字段：%s" % (emitted - set(self.golden["positions_row_fields"])))

    def test_positions_sample_is_broker_real_emit(self):
        """§A1 样例合法性锁：采样文件的行键集 == XtBroker.query_positions 真实映射产出的键集
        （行为面，非 AST 文本）。emit 路径加/删键而不同步样例 → 红；样例凭空虚增键 → 也红。
        这条锁的存在理由：样例本身若与真实产出脱钩，采样锁会退化成又一份手喂合成行。
        """
        real = _xt_broker_emit_keys()
        for i, row in enumerate(_load_positions_sample()):
            self.assertEqual(set(row.keys()), real,
                             "第 %d 行样例键集与 broker.py 真实 emit 键集漂移（多=%s 少=%s）" % (
                                 i,
                                 sorted(set(row.keys()) - real),
                                 sorted(real - set(row.keys()))))

    def test_positions_sample_golden_consistency(self):
        """§A1 静态面：golden 登记集 == 样例键集 ∪ {user_id}（on_positions 追加腿）。
        与动态 test_positions_row_legs 互为印证：不跑 handler 也能在纯文件面钉住漂移。
        """
        with open(GOLDEN_PATH, encoding="utf-8") as f:
            golden = json.load(f)
        for i, row in enumerate(_load_positions_sample()):
            self.assertEqual(set(row.keys()) | {"user_id"},
                             set(golden["positions_row_emitted_fields"]),
                             "第 %d 行样例键集 ∪ {user_id} 与 golden 登记集不等" % i)


class TestEveryEmittedLegIsReceived(unittest.TestCase):
    """② golden 声明的每条发出字段都必须存在于 Go 信封反射集（丢腿负向锁）。"""

    def setUp(self):
        with open(GOLDEN_PATH, encoding="utf-8") as f:
            self.golden = json.load(f)

    def test_gateway_emitted_subset_of_envelope(self):
        envelope = set(self.golden["report_event_fields"])
        for ev_type, keys in self.golden["gateway_emitted_fields"].items():
            orphan = set(keys) - envelope
            self.assertFalse(orphan, "事件 %s 发出了 Go 信封没有的字段 %s（会被 encoding/json 静默丢弃）"
                             % (ev_type, sorted(orphan)))

    def test_consumed_subset_of_emitted(self):
        """Go 声称消费的字段，**发出侧**必须真的发（否则消费的是恒零值假腿）。

        §CARRIER-SHADOW（2026-11-05）把"发出侧"从一个变成两个：handler.py（xtquant 回调那代）
        与 report_uplink.py（盒子本地普通进程那代）共用**同一份信封契约**，而 carrier_shadow
        这一类只有后者会发。只看 gateway_emitted_fields 会把"上行腿真发的字段"判成假腿，
        把契约里的 consumed 面逼成空集（那才是真的把断腿藏起来）。
        因此判据改成 **两代发出集的并集**，并额外锁一条更强的：
        某事件类型在 handler 那代**整类缺席**时，它的 consumed 必须落在 uplink 那代的发出集里
        ——并集不许变成"两边各写一半也能过"的松口子。
        """
        uplink = self.golden.get("report_uplink_emitted_fields", {})
        for ev_type, keys in self.golden["consumed_by_event"].items():
            gw = set(self.golden["gateway_emitted_fields"].get(ev_type, []))
            emitted = gw | set(uplink.get(ev_type, []))
            ghost = set(keys) - emitted
            self.assertFalse(ghost, "事件 %s 消费了两代发出侧都未发出的字段 %s" % (ev_type, sorted(ghost)))
            if not gw:  # handler 那代整类没有这一类 ⇒ 只能由上行腿那代证实
                self.assertTrue(set(keys) <= set(uplink.get(ev_type, [])),
                                "事件 %s 的 consumed 没落在 report_uplink_emitted_fields 里：%s"
                                % (ev_type, sorted(set(keys) - set(uplink.get(ev_type, [])))))

    def test_carrier_shadow_consumed_legs_are_uplink_emitted(self):
        """§CARRIER-SHADOW 新增事件类型的三点同步锁：emitter / golden / Go 消费面。

        carrier_shadow 的信封只有一枚业务键 shadow；行内字段面另有两面
        （shadow_row_fields＝Go 反射集、shadow_row_emitted_fields＝上行实际发出集），
        发出集必须严格是反射集的子集——user_id/seen_at 属 Go 侧自有列（归属由钥匙决定、
        到达时刻由 Go 盖），**结构上不该**出现在发出集里，这里就把它钉住。
        """
        g = self.golden
        self.assertIn("carrier_shadow", g["report_uplink_emitted_fields"],
                      "上行腿新增事件类型却没登记发出集（Go 侧消费面无从对照）")
        self.assertEqual(set(g["report_uplink_emitted_fields"]["carrier_shadow"]) -
                         set(g["report_event_fields"]), set(),
                         "carrier_shadow 发出了信封外的键（会被 encoding/json 静默丢弃）")
        self.assertEqual(g["consumed_by_event"]["carrier_shadow"], ["shadow"])
        rows = set(g["shadow_row_fields"])
        emitted = set(g["shadow_row_emitted_fields"])
        self.assertTrue(emitted < rows, "影子行发出集必须是 Go 反射集的真子集")
        self.assertEqual(rows - emitted, {"user_id", "seen_at"},
                         "只有这两列属 Go 侧自有（归属来自钥匙、到达时刻来自本机时钟）")

    def test_rule_shadow_hits_consumed_legs_are_uplink_emitted(self):
        """§RULE-SHADOW-HITS-CLOUD（2026-12-27）：影子命中聚合事件只走上行腿。"""
        g = self.golden
        self.assertIn("rule_shadow_hits", g["report_uplink_emitted_fields"])
        self.assertEqual(set(g["report_uplink_emitted_fields"]["rule_shadow_hits"]),
                         {"type", "user_id", "day", "at", "strategy_version", "snapshot"})
        self.assertEqual(set(g["consumed_by_event"]["rule_shadow_hits"]),
                         {"at", "day", "snapshot", "strategy_version"})
        self.assertTrue(set(g["consumed_by_event"]["rule_shadow_hits"]) <=
                        set(g["report_uplink_emitted_fields"]["rule_shadow_hits"]))

    def test_protective_diag_consumed_legs_are_uplink_emitted(self):
        """§PROTECTIVE-WATERLINE（2026-12-29）：保护诊断聚合事件只走上行腿，行数组键用 protective_rows。"""
        g = self.golden
        self.assertIn("protective_diag", g["report_uplink_emitted_fields"])
        emitted = set(g["report_uplink_emitted_fields"]["protective_diag"])
        consumed = set(g["consumed_by_event"]["protective_diag"])
        self.assertEqual(emitted, {
            "type", "user_id", "version", "day", "at", "counts",
            "protective_rows", "more", "dropped"})
        self.assertEqual(consumed, {
            "at", "counts", "day", "dropped", "more", "protective_rows",
            "version"})
        self.assertTrue(consumed <= emitted)
        self.assertNotIn("rows", emitted)
        self.assertIn("protective_rows", emitted)


class TestBridgeTradePathKeepsLegs(unittest.TestCase):
    """queued 通道（文件/HTTP 桥回报）同锁：桥成交经 gateway._do_dispatch_result 转发时
    trade_id/name/stamp_tax 三条腿不得在网关中转时被吃掉。"""

    def test_dispatch_trade_forwards_legs(self):
        payload = _bridge_trade_payload()
        self.assertEqual(payload["trade_id"], "T-M4")
        self.assertEqual(payload["name"], "贵州茅台")
        self.assertIn("stamp_tax", payload)  # 桥 DEAL 行独有腿
        with open(GOLDEN_PATH, encoding="utf-8") as f:
            golden = json.load(f)
        self.assertTrue(set(payload.keys()) <= set(golden["gateway_emitted_fields"]["trade"]),
                        "桥转发发出了 golden 未登记的 trade 字段")


if __name__ == "__main__":
    unittest.main()
