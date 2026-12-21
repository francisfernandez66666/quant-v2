#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§EVAL03-20261220 只读执行质量（TCA）报表：滑点 / 成交率 / 延迟分布 / TWAP 回放。

输入 JSON（只读账本导出，不改生产表）：
  {"orders": [{"order_id","symbol","side","signal_price","remark","qty","created_at",
               "account","strategy","session","status"}],
   "fills":  [{"order_id","symbol","side","price","qty","fee","ts"}],
   "bars":   [{"ts","price"}]   # 可选：TWAP 回放用分钟线/盘口切片
  }
口径：
  * 成交均价按 fills_effective 加权；同一委托多笔部分成交只算一次委托；
  * 决策价优先 signal_price，缺失时从委托备注 `p<价格*100>` 兜底（除以 100），仍缺 -> "unknown"；
  * 滑点 bps 不利方向为正：buy=(fill-decision)/decision*10000，
    sell=(decision-fill)/decision*10000；缺决策价 -> "unknown"（不画 0）；
  * 无成交委托不计算均价/滑点（不除零）；延迟缺时间戳 -> null；
  * 时区：所有时间戳解析为绝对时间，naive 时间按北京时间 UTC+8（固定偏移，不依赖宿主机时区）；
  * 延迟定义：首笔成交时间 - 委托创建时间（毫秒）；
  * 分组：日期 / 账号 / 标的 / 时段 / 战法（缺失统一 unknown）；
  * TWAP 回放：固定时间切片均价 vs 一次性首片价，仅纸面比较，不接实盘。
用法：
  python3 scripts/tca_report.py --selftest
  python3 scripts/tca_report.py --input fixtures/tca.json [--out-dir runs/tca] [--format json,md,csv]
"""
import argparse
import csv
import datetime as dt
import json
import os
import re
import sys
from collections import defaultdict

CST = dt.timezone(dt.timedelta(hours=8))
REMARK_P_RE = re.compile(r"(?:^|\s)p(\d+(?:\.\d+)?)(?:\s|$)")
SESSION_WINDOWS = (
    ("morning", dt.time(9, 30), dt.time(11, 30)),
    ("afternoon", dt.time(13, 0), dt.time(15, 0)),
)


def parse_ts(v):
    """解析 ISO/RFC3339 时间戳为 aware datetime；naive 按北京时间 +08:00；失败返回 None。"""
    if not v or not isinstance(v, str):
        return None
    s = v.strip()
    if not s:
        return None
    try:
        d = dt.datetime.fromisoformat(s.replace("Z", "+00:00"))
    except ValueError:
        for fmt in ("%Y-%m-%d %H:%M:%S", "%Y/%m/%d %H:%M:%S", "%Y%m%d%H%M%S"):
            try:
                d = dt.datetime.strptime(s, fmt)
                break
            except ValueError:
                d = None
        if d is None:
            return None
    if d.tzinfo is None:
        d = d.replace(tzinfo=CST)
    return d.astimezone(CST)


def decision_price(order):
    """决策价：signal_price 优先，其次备注 p<price*100> 兜底；返回 (price|None, source)。"""
    sig = order.get("signal_price")
    if sig is not None:
        try:
            v = float(sig)
            if v > 0:
                return v, "signal_price"
        except (TypeError, ValueError):
            pass
    remark = order.get("remark") or order.get("remark_text") or ""
    m = REMARK_P_RE.search(str(remark))
    if m:
        try:
            v = float(m.group(1)) / 100.0
            if v > 0:
                return v, "remark"
        except ValueError:
            pass
    return None, "unknown"


def infer_session(order, created):
    explicit = (order.get("session") or "").strip().lower()
    if explicit:
        return explicit
    if created is None:
        return "unknown"
    t = created.timetz().replace(tzinfo=None)
    for name, lo, hi in SESSION_WINDOWS:
        if lo <= t <= hi:
            return name
    return "unknown"


def slippage_bps(side, decision, fill_price):
    if decision is None or decision <= 0 or fill_price is None or fill_price <= 0:
        return "unknown"
    if side == "buy":
        return (fill_price - decision) / decision * 10000.0
    if side == "sell":
        return (decision - fill_price) / decision * 10000.0
    return "unknown"


def _pct(vals, p):
    if not vals:
        return None
    s = sorted(vals)
    idx = max(0, min(len(s) - 1, int(round((len(s) - 1) * p))))
    return s[idx]


def twap_replay(orders, bars, slices=5):
    """一次性下单 vs 固定时间切片 TWAP 的滑点对比（只读纸面回放）。"""
    parsed = []
    for b in bars or []:
        ts = parse_ts(b.get("ts"))
        try:
            price = float(b.get("price"))
        except (TypeError, ValueError):
            continue
        if ts is not None and price > 0:
            parsed.append((ts, price))
    parsed.sort(key=lambda x: x[0])
    if len(parsed) < 2:
        return {"available": False, "reason": "missing_bars"}
    prices = [p for _, p in parsed]
    n = max(2, min(int(slices or 5), len(prices)))
    step = len(prices) / float(n)
    twap_prices = []
    for i in range(n):
        idx = min(len(prices) - 1, int(i * step))
        twap_prices.append(prices[idx])
    twap_price = sum(twap_prices) / len(twap_prices)
    one_shot = prices[0]
    out = {
        "available": True,
        "slices": n,
        "one_shot_price": round(one_shot, 6),
        "twap_price": round(twap_price, 6),
        "bars": len(prices),
        "orders": [],
    }
    for o in orders:
        dec, src = decision_price(o)
        side = (o.get("side") or "unknown").lower()
        one_bps = slippage_bps(side, dec, one_shot)
        twap_bps = slippage_bps(side, dec, twap_price)
        if one_bps == "unknown" or twap_bps == "unknown":
            out["orders"].append({"order_id": str(o.get("order_id")), "decision_source": src,
                                  "one_shot_bps": "unknown", "twap_bps": "unknown",
                                  "improvement_bps": "unknown"})
            continue
        out["orders"].append({
            "order_id": str(o.get("order_id")),
            "decision_source": src,
            "one_shot_bps": round(one_bps, 2),
            "twap_bps": round(twap_bps, 2),
            "improvement_bps": round(one_bps - twap_bps, 2),
        })
    return out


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
    total_notional = 0.0
    filled_orders = 0
    partial_orders = 0
    canceled_orders = 0
    unknown_decision = 0
    slipe_bps = []
    latencies_ms = []
    group_orders = defaultdict(lambda: {"orders": 0, "filled": 0, "partial": 0,
                                        "canceled": 0, "fee": 0.0, "slippage": [],
                                        "latency": []})
    for o in orders:
        oid = str(o.get("order_id"))
        fs = by_order.get(oid, [])
        filled_qty = sum(float(f.get("qty") or 0) for f in fs)
        fee = sum(float(f.get("fee") or 0) for f in fs)
        total_fee += fee
        created = parse_ts(o.get("created_at"))
        session = infer_session(o, created)
        day = created.date().isoformat() if created else "unknown"
        account = o.get("account") or "unknown"
        strategy = o.get("strategy") or "unknown"
        symbol = o.get("symbol") or "unknown"
        status = str(o.get("status") or "").lower()
        canceled = bool(o.get("canceled")) or status in (
            "canceled", "cancelled", "rejected", "withdrawn", "failed")
        if canceled:
            canceled_orders += 1
        if fs and len(fs) > 1:
            partial_orders += 1
        dec, dec_src = decision_price(o)
        row = {
            "order_id": oid,
            "account": account,
            "strategy": strategy,
            "session": session,
            "date": day,
            "symbol": symbol,
            "side": (o.get("side") or "unknown").lower(),
            "filled_qty": filled_qty,
            "fill_count": len(fs),
            "fee": round(fee, 4),
            "avg_fill_price": None,
            "decision_price": round(dec, 6) if dec is not None else "unknown",
            "decision_source": dec_src,
            "slippage_bps": "unknown",
            "latency_ms": None,
        }
        if filled_qty > 0:
            filled_orders += 1
            notional = sum(float(f.get("price") or 0) * float(f.get("qty") or 0) for f in fs)
            total_notional += notional
            avg = notional / filled_qty
            row["avg_fill_price"] = round(avg, 6)
            bps = slippage_bps(row["side"], dec, avg)
            if bps == "unknown":
                unknown_decision += 1
            else:
                bps = float(bps)
                row["slippage_bps"] = round(bps, 2)
                slipe_bps.append(bps)
            t1 = parse_ts(fs[0].get("ts"))
            if created and t1:
                ms = (t1 - created).total_seconds() * 1000.0
                row["latency_ms"] = round(ms, 1)
                latencies_ms.append(ms)
        rows.append(row)
        for gkey in (
            ("date", day), ("account", account), ("symbol", symbol),
            ("session", session), ("strategy", strategy),
        ):
            g = group_orders[gkey]
            g["orders"] += 1
            if filled_qty > 0:
                g["filled"] += 1
            if fs and len(fs) > 1:
                g["partial"] += 1
            if canceled:
                g["canceled"] += 1
            g["fee"] += fee
            if isinstance(row["slippage_bps"], (int, float)):
                g["slippage"].append(float(row["slippage_bps"]))
            if row["latency_ms"] is not None:
                g["latency"].append(float(row["latency_ms"]))

    def summarize_group(kind, key, g):
        n = g["orders"]
        return {
            "dimension": kind,
            "key": key,
            "orders": n,
            "filled_orders": g["filled"],
            "fill_rate": round(g["filled"] / n, 4) if n else None,
            "partial_orders": g["partial"],
            "canceled_orders": g["canceled"],
            "cancel_rate": round(g["canceled"] / n, 4) if n else None,
            "fee": round(g["fee"], 4),
            "avg_slippage_bps": round(sum(g["slippage"]) / len(g["slippage"]), 2) if g["slippage"] else None,
            "p50_latency_ms": round(_pct(g["latency"], 0.50), 1) if g["latency"] else None,
            "p95_latency_ms": round(_pct(g["latency"], 0.95), 1) if g["latency"] else None,
        }

    groups = []
    for (kind, key), g in sorted(group_orders.items(), key=lambda kv: (kv[0][0], str(kv[0][1]))):
        groups.append(summarize_group(kind, key, g))

    total_orders = len(orders)
    report = {
        "schema": "tca_report_v1",
        "note": "slippage_bps positive = adverse cost; unknown means missing decision price; "
                "latency_ms = first_fill - order_created (naive timestamps assumed UTC+8)",
        "summary": {
            "total_orders": total_orders,
            "filled_orders": filled_orders,
            "fill_rate": round(filled_orders / total_orders, 4) if total_orders else None,
            "partial_orders": partial_orders,
            "partial_fill_rate": round(partial_orders / filled_orders, 4) if filled_orders else None,
            "canceled_orders": canceled_orders,
            "cancel_rate": round(canceled_orders / total_orders, 4) if total_orders else None,
            "unknown_decision_orders": unknown_decision,
            "orphan_fills": orphan_fills,
            "total_fee": round(total_fee, 4),
            "fee_bps_of_notional": (round(total_fee / total_notional * 10000.0, 2)
                                    if total_notional > 0 else None),
            "avg_slippage_bps": round(sum(slipe_bps) / len(slipe_bps), 2) if slipe_bps else None,
            "p50_latency_ms": round(_pct(latencies_ms, 0.50), 1) if latencies_ms else None,
            "p95_latency_ms": round(_pct(latencies_ms, 0.95), 1) if latencies_ms else None,
        },
        "groups": groups,
        "orders": rows,
    }
    if data.get("bars"):
        report["twap_replay"] = twap_replay(orders, data.get("bars"),
                                            data.get("twap_slices", 5))
    return report


def render_markdown(report):
    s = report["summary"]
    lines = [
        "# TCA 执行质量报表",
        "",
        "口径：滑点 bps 不利方向为正；`unknown` 表示缺决策价；延迟=首笔成交-委托创建（ms）。",
        "",
        "## 汇总",
        "",
        "| 指标 | 值 |",
        "|---|---|",
        f"| 委托数 | {s['total_orders']} |",
        f"| 成交委托 | {s['filled_orders']} |",
        f"| 成交率 | {s['fill_rate']} |",
        f"| 部分成交委托 | {s['partial_orders']} |",
        f"| 撤单/废单率 | {s['cancel_rate']} |",
        f"| 缺决策价委托 | {s['unknown_decision_orders']} |",
        f"| 费用合计 | {s['total_fee']} |",
        f"| 平均滑点 bps | {s['avg_slippage_bps']} |",
        f"| P50 延迟 ms | {s['p50_latency_ms']} |",
        f"| P95 延迟 ms | {s['p95_latency_ms']} |",
        "",
        "## 分组",
        "",
        "| 维度 | 键 | 委托 | 成交率 | 撤单率 | 平均滑点 bps | 费用 |",
        "|---|---|---|---|---|---|---|",
    ]
    for g in report.get("groups", []):
        lines.append(f"| {g['dimension']} | {g['key']} | {g['orders']} | {g['fill_rate']} | "
                     f"{g['cancel_rate']} | {g['avg_slippage_bps']} | {g['fee']} |")
    tw = report.get("twap_replay")
    if tw:
        lines += ["", "## TWAP 回放", ""]
        if not tw.get("available"):
            lines.append(f"不可用：{tw.get('reason')}")
        else:
            lines.append(f"切片数 {tw['slices']}，一次性价 {tw['one_shot_price']}，"
                         f"TWAP 价 {tw['twap_price']}（improvement_bps>0 表示 TWAP 更优）")
            lines += ["", "| 委托 | 一次性 bps | TWAP bps | 改善 bps |", "|---|---|---|---|"]
            for o in tw.get("orders", []):
                lines.append(f"| {o['order_id']} | {o['one_shot_bps']} | {o['twap_bps']} | "
                             f"{o['improvement_bps']} |")
    return "\n".join(lines) + "\n"


def write_csv(path, rows):
    cols = ["order_id", "account", "strategy", "session", "date", "symbol", "side",
            "filled_qty", "fill_count", "fee", "avg_fill_price", "decision_price",
            "decision_source", "slippage_bps", "latency_ms"]
    with open(path, "w", encoding="utf-8", newline="") as fh:
        w = csv.DictWriter(fh, fieldnames=cols)
        w.writeheader()
        for r in rows:
            w.writerow({k: r.get(k, "") for k in cols})


def selftest():
    fixture = {
        "orders": [
            {"order_id": "o1", "symbol": "600000", "side": "buy", "signal_price": 10.0, "qty": 200,
             "created_at": "2026-12-01T09:30:00+08:00", "account": "a1", "strategy": "n_shape"},
            {"order_id": "o2", "symbol": "300001", "side": "sell", "qty": 100,
             "remark": "p2000", "created_at": "2026-12-01T09:31:00+08:00", "account": "a1",
             "strategy": "dragon"},
            {"order_id": "o3", "symbol": "000001", "side": "buy", "signal_price": 12.0, "qty": 100,
             "created_at": "2026-12-01 09:32:00", "status": "canceled"},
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
        "bars": [
            {"ts": "2026-12-01T09:30:00+08:00", "price": 10.0},
            {"ts": "2026-12-01T09:31:00+08:00", "price": 10.1},
            {"ts": "2026-12-01T09:32:00+08:00", "price": 10.05},
            {"ts": "2026-12-01T09:33:00+08:00", "price": 10.0},
        ],
        "twap_slices": 3,
    }
    r = build_report(fixture)
    o1 = r["orders"][0]
    assert o1["avg_fill_price"] == 10.1, o1
    assert abs(o1["slippage_bps"] - 100.0) < 0.01, o1
    # o2 缺 signal_price，从 remark p2000 兜底为 20.0：sell 不利滑点=(20-19.8)/20*10000=100bps
    assert r["orders"][1]["decision_source"] == "remark", r["orders"][1]
    assert abs(r["orders"][1]["slippage_bps"] - 100.0) < 0.01, r["orders"][1]
    assert r["orders"][2]["avg_fill_price"] is None, r["orders"][2]
    assert r["orders"][2]["slippage_bps"] == "unknown"
    assert r["summary"]["partial_orders"] == 1
    assert r["summary"]["orphan_fills"] == 1
    assert r["summary"]["fill_rate"] == round(2 / 3, 4)
    assert r["summary"]["unknown_decision_orders"] == 0
    assert r["summary"]["canceled_orders"] == 1
    assert abs(r["summary"]["p50_latency_ms"] - 500.0) < 1.0
    assert r["summary"]["avg_slippage_bps"] == 100.0
    dims = {g["dimension"] for g in r["groups"]}
    assert {"date", "account", "symbol", "session", "strategy"} <= dims
    tw = r["twap_replay"]
    assert tw["available"] and tw["slices"] == 3
    assert "improvement_bps" in tw["orders"][0]
    # 缺失决策价必须保持 unknown，不得画 0。
    miss = build_report({"orders": [{"order_id": "x", "symbol": "1", "side": "buy",
                                     "created_at": "2026-12-01T09:30:00"}],
                         "fills": [{"order_id": "x", "price": 10, "qty": 1,
                                    "ts": "2026-12-01T09:30:01"}]})
    assert miss["orders"][0]["slippage_bps"] == "unknown"
    assert miss["summary"]["unknown_decision_orders"] == 1
    # 无 bars 的 TWAP 必须标不可用。
    assert build_report({"orders": [], "fills": []}).get("twap_replay") is None
    print("TCA_SELFTEST_OK")
    return 0


def main(argv):
    ap = argparse.ArgumentParser(description="read-only TCA report")
    ap.add_argument("--selftest", action="store_true")
    ap.add_argument("--input")
    ap.add_argument("--out")
    ap.add_argument("--out-dir", default="runs/tca")
    ap.add_argument("--format", default="json,md,csv")
    args = ap.parse_args(argv)
    if args.selftest:
        return selftest()
    if not args.input:
        ap.error("--input required (or --selftest)")
    with open(args.input, encoding="utf-8") as fh:
        report = build_report(json.load(fh))
    if args.out:
        os.makedirs(os.path.dirname(os.path.abspath(args.out)), exist_ok=True)
        with open(args.out, "w", encoding="utf-8") as fh:
            fh.write(json.dumps(report, ensure_ascii=False, indent=2) + "\n")
    formats = [x.strip() for x in args.format.split(",") if x.strip()]
    if args.out_dir and formats:
        os.makedirs(args.out_dir, exist_ok=True)
        if "json" in formats:
            with open(os.path.join(args.out_dir, "tca_report.json"), "w", encoding="utf-8") as fh:
                fh.write(json.dumps(report, ensure_ascii=False, indent=2) + "\n")
        if "md" in formats:
            with open(os.path.join(args.out_dir, "tca_report.md"), "w", encoding="utf-8") as fh:
                fh.write(render_markdown(report))
        if "csv" in formats:
            write_csv(os.path.join(args.out_dir, "tca_orders.csv"), report["orders"])
    if not args.out and not args.out_dir:
        print(json.dumps(report, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
