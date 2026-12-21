# -*- coding: utf-8 -*-
"""§EVAL03-20261220 independent tests for scripts/tca_report.py."""
import importlib.util
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("tca_report", ROOT / "scripts" / "tca_report.py")
tca = importlib.util.module_from_spec(spec)
spec.loader.exec_module(tca)


def test_remark_fallback_and_unknown():
    assert tca.decision_price({"remark": "p1234"}) == (12.34, "remark")
    assert tca.decision_price({"signal_price": 10.0, "remark": "p9999"}) == (10.0, "signal_price")
    assert tca.decision_price({"remark": "no price"}) == (None, "unknown")


def test_slippage_direction_and_unknown():
    assert abs(tca.slippage_bps("buy", 10.0, 10.1) - 100.0) < 1e-6
    assert abs(tca.slippage_bps("sell", 10.0, 9.9) - 100.0) < 1e-6
    assert tca.slippage_bps("buy", None, 10.0) == "unknown"
    assert tca.slippage_bps("unknown", 10.0, 10.0) == "unknown"


def test_naive_timestamp_is_shanghai_not_host_tz():
    d = tca.parse_ts("2026-12-01 09:30:00")
    assert d.utcoffset().total_seconds() == 8 * 3600
    assert tca.infer_session({}, d) == "morning"


def test_grouping_and_twap():
    data = {
        "orders": [
            {"order_id": "1", "symbol": "600000", "side": "buy", "signal_price": 10.0,
             "created_at": "2026-12-01T09:30:00+08:00", "account": "u1", "strategy": "s1"},
            {"order_id": "2", "symbol": "300001", "side": "sell", "remark": "p1000",
             "created_at": "2026-12-01T13:30:00+08:00", "account": "u2", "strategy": "s2"},
        ],
        "fills": [
            {"order_id": "1", "price": 10.0, "qty": 100, "fee": 1, "ts": "2026-12-01T09:30:02+08:00"},
            {"order_id": "2", "price": 9.9, "qty": 100, "fee": 1, "ts": "2026-12-01T13:30:01+08:00"},
        ],
        "bars": [
            {"ts": "2026-12-01T09:30:00+08:00", "price": 10.0},
            {"ts": "2026-12-01T09:31:00+08:00", "price": 10.2},
            {"ts": "2026-12-01T09:32:00+08:00", "price": 10.4},
        ],
        "twap_slices": 3,
    }
    r = tca.build_report(data)
    keys = {(g["dimension"], g["key"]) for g in r["groups"]}
    assert ("account", "u1") in keys and ("session", "afternoon") in keys
    assert ("strategy", "s2") in keys and ("symbol", "300001") in keys
    tw = r["twap_replay"]
    assert tw["available"]
    # buy at twap avg 10.2 vs one-shot 10.0 -> TWAP worse by ~200bps => improvement negative
    o1 = [o for o in tw["orders"] if o["order_id"] == "1"][0]
    assert o1["improvement_bps"] < 0
    md = tca.render_markdown(r)
    assert "TCA 执行质量报表" in md and "TWAP 回放" in md


def test_empty_no_divzero():
    r = tca.build_report({"orders": [], "fills": []})
    assert r["summary"]["fill_rate"] is None
    assert r["summary"]["avg_slippage_bps"] is None
    assert r["summary"]["p95_latency_ms"] is None
