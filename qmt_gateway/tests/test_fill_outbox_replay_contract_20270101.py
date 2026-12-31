# test_fill_outbox_replay_contract_20270101.py -- WQ3 / §492。
# 中文注释：按盒端 apply_fill 与 outbox_enqueue 的真实故障序列注入边界失败，
# 验证「本地账已提交但上行丢失」只能靠重复 DEAL 补排修复，且绝不双记持仓。
import os
import sys
import tempfile

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from handler import ReportHandler  # noqa: E402
from store import Store  # noqa: E402


def _fresh():
    fd, path = tempfile.mkstemp(suffix=".db")
    os.close(fd)
    os.unlink(path)
    st = Store(path)
    h = ReportHandler(st, "http://127.0.0.1:1/report", "test-token")
    return st, h, path


def _fill_ev(trade_id="T-20270101-1", user_id=""):
    ev = {"type": "trade", "code": "600519.SH", "side": "买入", "price": 10.0,
          "qty": 100, "amount": 1000.0, "trade_id": trade_id,
          "order_id": "O-1", "signal_id": "buy:600519.SH:dragon:20270101",
          "traded_at": "2027-01-01 10:00:00"}
    if user_id:
        ev["user_id"] = user_id
    return ev


def test_outbox_enqueue_failure_then_duplicate_replay_repairs():
    st, h, path = _fresh()
    try:
        real_enqueue = st.outbox_enqueue

        def _broken_enqueue(payload):
            raise RuntimeError("injected outbox failure")

        st.outbox_enqueue = _broken_enqueue
        ev = _fill_ev()
        # apply_fill 已提交，_push 的 outbox 入队抛错：on_trade 兜住异常返回 False。
        assert h.on_trade(dict(ev)) is False
        assert st.outbox_oldest() is None
        assert {r["ts_code"]: r["qty"] for r in st.list_positions()}["600519.SH"] == 100
        # 恢复队列腿，桥重报同一 DEAL：判重但补排，持仓绝不翻倍。
        st.outbox_enqueue = real_enqueue
        assert h.on_trade(dict(ev)) is True
        row = st.outbox_oldest()
        assert row is not None and row[1]["trade_id"] == ev["trade_id"]
        assert {r["ts_code"]: r["qty"] for r in st.list_positions()}["600519.SH"] == 100
        # 已发墓碑后再次重放：不再补排。
        st.outbox_delete(row[0])
        assert h.on_trade(dict(ev)) is False
        assert st.outbox_oldest() is None
        assert {r["ts_code"]: r["qty"] for r in st.list_positions()}["600519.SH"] == 100
    finally:
        st.close()
        if os.path.exists(path):
            os.unlink(path)


def test_apply_fill_failure_leaves_no_outbox_and_recovers_on_replay():
    st, h, path = _fresh()
    try:
        real_apply = st.apply_fill

        def _broken_apply(ev):
            raise RuntimeError("injected fill failure")

        st.apply_fill = _broken_apply
        ev = _fill_ev("T-20270101-2")
        assert h.on_trade(dict(ev)) is False
        assert st.outbox_oldest() is None
        st.apply_fill = real_apply
        assert h.on_trade(dict(ev)) is True
        row = st.outbox_oldest()
        assert row is not None and row[1]["trade_id"] == ev["trade_id"]
        assert {r["ts_code"]: r["qty"] for r in st.list_positions()}["600519.SH"] == 100
    finally:
        st.close()
        if os.path.exists(path):
            os.unlink(path)


def test_event_key_account_scope_distinguishes_two_uids():
    st, h, path = _fresh()
    try:
        a = {"type": "trade", "trade_id": "T-SAME", "code": "600519.SH", "user_id": "u_a"}
        b = {"type": "trade", "trade_id": "T-SAME", "code": "600519.SH", "user_id": "u_b"}
        ka, kb = st.outbox_event_key(a), st.outbox_event_key(b)
        assert ka and kb and ka != kb
        # 同一 trade_id 的不同账号事件互不顶掉对方的补排幂等键。
        assert st.repair_trade_outbox(a) is True
        assert st.repair_trade_outbox(b) is True
        assert st.outbox_count() == 2
        assert st.repair_trade_outbox(a) is False
        assert st.repair_trade_outbox(b) is False
    finally:
        st.close()
        if os.path.exists(path):
            os.unlink(path)
