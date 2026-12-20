#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§EVAL03-20261220 只读执行质量（TCA）报表：滑点 / 成交率 / 延迟分布。

输入 JSON（只读账本导出，不改生产表）：
  {"orders": [{"order_id","symbol","side","signal_price","qty","created_at"}],
   "fills":  [{"order_id","symbol","side","price","qty","fee","ts"}]}
口径：
  * 成交均价按 fills 加权；同一委托多笔部分成交只算一次委托；
  * 滑点 bps 定义为不利方向为正：buy=(fill-signal)/signal*10000，
    sell=(signal-fill)/signal*10000；缺 signal_price -> "unknown"（不画 0）；
  * 无成交委托不计算均价/滑点（不除零）；延迟缺时间戳 -> null。
用法：
  python3 scripts/tca_report.py --selftest
  python3 scripts/tca_report.py --input fixtures/tca.json [--out runs/tca/report.json]
"""
import argparse
import datetime as dt
import json
import sys
from collections import defaultdict


def _parse_ts(v):
    if not v or not isinstance(v, str):
        return None
    try:
        return dt.datetime.fromisoformat(v.replace("Z", "+00:00"))
    except ValueError:
        return None


def build_report(data):
    orders = data.get("orders") or []
    fills = data.get("fills") or []
    by_order = defaultdict(list)
    orphan_fills = 0
    order_ids = {str(o.get("order_id")) for o in orders if o.get("order_id") is not None}
    for f in fills:
        oid = str(f.get("order_id"))
        if oid not in order_ids:
            orphan_fills += 1
            continue
        by_order[oid].append(f)

    rows = []
    total_fee = 0.0
    filled_orders = 0
    partial_orders = 0
    unknown_decision = 0
    slipe_bps = []
    latencies_ms = []
    for o in orders:
        oid = str(o.get("order_id"))
        fs = by_order.get(oid, [])
        filled_qty = sum(float(f.get("qty") or 0) for f in fs)
        fee = sum(float(f.get("fee") or 0) for f in fs)
        total_fee += fee
        if fs and len(fs) > 1:
            partial_orders += 1
        signal = o.get("signal_price")
        row = {
            "order_id": oid,
            "symbol": o.get("symbol") or "unknown",
            "side": (o.get("side") or "unknown").lower(),
            "filled_qty": filled_qty,
            "fill_count": len(fs),
            "fee": round(fee, 4),
            "avg_fill_price": None,
            "slippage_bps": "unknown",
            "latency_ms": None,
        }
        if filled_qty > 0:
            filled_orders += 1
            avg = sum(float(f.get("price") or 0) * float(f.get("qty") or 0) for f in fs) / filled_qty
            row["avg_fill_price"] = round(avg, 6)
            if signal is None or float(signal) <= 0:
                unknown_decision += 1
            else:
                sig = float(signal)
                bps = ((avg - sig) / sig * 10000.0 if row["side"] == "buy"
                       else (sig - avg) / sig * 10000.0)
                row["slippage_bps"] = round(bps, 2)
                slipe_bps.append(bps)
            t0 = _parse_ts(o.get("created_at"))
            t1 = _parse_ts(fs[0].get("ts"))
            if t0 and t1:
                ms = (t1 - t0).total_seconds() * 1000.0
                row["latency_ms"] = round(ms, 1)
                latencies_ms.append(ms)
        rows.append(row)

    total_orders = len(orders)
    return {
        "schema": "tca_report_v1",
        "note": "slippage_bps positive = adverse cost; unknown means missing signal_price",
        "summary": {
            "total_orders": total_orders,
            "filled_orders": filled_orders,
            "fill_rate": round(filled_orders / total_orders, 4) if total_orders else None,
            "partial_orders": partial_orders,
            "unknown_decision_orders": unknown_decision,
            "orphan_fills": orphan_fills,
            "total_fee": round(total_fee, 4),
            "avg_slippage_bps": round(sum(slipe_bps) / len(slipe_bps), 2) if slipe_bps else None,
            "p50_latency_ms": sorted(latencies_ms)[(len(latencies_ms) - 1) // 2] if latencies_ms else None,
            "p95_latency_ms": (sorted(latencies_ms)[max(0, int(len(latencies_ms) * 0.95) - 1)]
                               if latencies_ms else None),
        },
        "orders": rows,
    }


def selftest():
    fixture = {
        "orders": [
            {"order_id": "o1", "symbol": "600000", "side": "buy", "signal_price": 10.0, "qty": 200,
             "created_at": "2026-12-01T09:30:00+08:00"},
            {"order_id": "o2", "symbol": "300001", "side": "sell", "qty": 100,
             "created_at": "2026-12-01T09:31:00+08:00"},
            {"order_id": "o3", "symbol": "000001", "side": "buy", "signal_price": 12.0, "qty": 100},
        ],
        "fills": [
            {"order_id": "o1", "symbol": "600000", "side": "buy", "price": 10.0, "qty": 100,
             "fee": 1.0, "ts": "2026-12-01T09:30:01+08:00"},
            {"order_id": "o1", "symbol": "600000", "side": "buy", "price": 10.2, "qty": 100,
             "fee": 1.0, "ts": "2026-12-01T09:30:02+08:00"},
            {"order_id": "o2", "symbol": "300001", "side": "sell", "price": 19.8, "qty": 100,
             "fee": 2.0, "ts": "2026-12-01T09:31:00.500+08:00"},
            {"order_id": "orphan", "symbol": "000001", "side": "buy", "price": 1, "qty": 1},
        ],
    }
    r = build_report(fixture)
    o1 = r["orders"][0]
    assert o1["avg_fill_price"] == 10.1, o1
    assert abs(o1["slippage_bps"] - 100.0) < 0.01, o1
    assert r["orders"][1]["slippage_bps"] == "unknown", r["orders"][1]
    assert r["orders"][2]["avg_fill_price"] is None, r["orders"][2]
    assert r["orders"][2]["slippage_bps"] == "unknown"
    assert r["summary"]["partial_orders"] == 1
    assert r["summary"]["orphan_fills"] == 1
    assert r["summary"]["fill_rate"] == round(2 / 3, 4)
    assert r["summary"]["unknown_decision_orders"] == 1
    assert abs(r["summary"]["p50_latency_ms"] - 500.0) < 1.0
    # 滑点方向反证：把未知决策价当 0 会让未知数消失，这里必须保持 unknown。
    assert r["summary"]["avg_slippage_bps"] == 100.0
    print("TCA_SELFTEST_OK")
    return 0


def main(argv):
    ap = argparse.ArgumentParser(description="read-only TCA report")
    ap.add_argument("--selftest", action="store_true")
    ap.add_argument("--input")
    ap.add_argument("--out")
    args = ap.parse_args(argv)
    if args.selftest:
        return selftest()
    if not args.input:
        ap.error("--input required (or --selftest)")
    with open(args.input, encoding="utf-8") as fh:
        report = build_report(json.load(fh))
    text = json.dumps(report, ensure_ascii=False, indent=2)
    if args.out:
        with open(args.out, "w", encoding="utf-8") as fh:
            fh.write(text + "\n")
    else:
        print(text)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
