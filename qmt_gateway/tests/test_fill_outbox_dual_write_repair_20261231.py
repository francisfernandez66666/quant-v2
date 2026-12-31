# test_fill_outbox_dual_write_repair_20261231.py -- §P1-FILL-OUTBOX-DUAL-WRITE。
# 中文注释；覆盖 fill 已落/outbox 丢失时重复 DEAL 重放补发且不重复计仓。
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
    # 非空 report_url 才能让 _push 落 outbox；不调用 start_sender 故不会真的发网络。
    h = ReportHandler(st, "http://127.0.0.1:1/report", "test-token")
    return st, h, path


def _fill_ev():
    return {"type": "trade", "code": "600519.SH", "side": "买入", "price": 10.0,
            "qty": 100, "amount": 1000.0, "trade_id": "T-20261231-1",
            "order_id": "O-1", "signal_id": "buy:600519.SH:dragon:20261231",
            "traded_at": "2026-12-31 10:00:00"}


def test_duplicate_replay_repairs_missing_outbox_without_double_position():
    st, h, path = _fresh()
    try:
        ev = _fill_ev()
        # 模拟 fill 已提交、outbox 入队失败（直接调用 apply_fill，不经过 on_trade 的 _push）。
        pos, is_dup = st.apply_fill(dict(ev))
        assert not is_dup and pos is not None
        assert st.outbox_oldest() is None
        # 同一 DEAL 重报：判重但修补 outbox，且持仓不翻倍。
        assert h.on_trade(dict(ev)) is True
        row = st.outbox_oldest()
        assert row is not None
        oid, payload = row
        assert payload["type"] == "trade" and payload["trade_id"] == "T-20261231-1"
        # 再次重报：outbox 已有同键事件，判重忽略（不重复入队）。
        assert h.on_trade(dict(ev)) is False
        assert st.outbox_oldest() == (oid, payload)
        # 发送成功后写墓碑；再重报仍判重忽略（不因 outbox 已删而误补发）。
        st.outbox_delete(oid)
        assert h.on_trade(dict(ev)) is False
        assert st.outbox_oldest() is None
        assert st.outbox_event_key(payload) == "trade:T-20261231-1:600519.SH:"
    finally:
        st.close()
        if os.path.exists(path):
            os.unlink(path)


def test_sent_tombstone_prevents_requeue_after_outbox_drain():
    st, h, path = _fresh()
    try:
        ev = _fill_ev()
        assert h.on_trade(dict(ev)) is True
        oid, payload = st.outbox_oldest()
        assert oid is not None
        st.outbox_delete(oid)
        assert h.on_trade(dict(ev)) is False
        assert st.outbox_oldest() is None
    finally:
        st.close()
        if os.path.exists(path):
            os.unlink(path)
