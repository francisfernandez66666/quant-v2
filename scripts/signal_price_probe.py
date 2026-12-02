#!/usr/bin/env python3
"""signal_price_probe.py — exact 信号价的日检探针（§SIGNAL-ATTRIBUTION / R16，2026-12-03）。

为什么要它：`signal_price_exact_enabled` 常开之后，载体把决策价写进委托备注，云端拆出来落
`fills.signal_price`。这条链路一旦哪天被柜台截断/载体回退/解析漂移，**屏上不会报错**，
只会显示一个看起来合理的旧价。日检探针就是为了让"静默劣化"变成一行 ok=0。

判定（只读，不改任何数据）：
  1. 取最近 7 天 `signal_price_source='exact'` 的成交；0 笔 ⇒ ok=0 reason=no_exact_fill_in_7d
     （要么常开没生效，要么连续 7 天没成交——两种都要人看一眼）；
  2. 每笔：signal_price>0、signal_kind 非空；
  3. 抽样一笔对账：与 orders.signal_price（云端下单腿，source='signal'）差值 ≤1%
     （载体自闭环没有 orders 行，这条只在能找到委托行时才检查）。

输出一行 `SIGNAL_PRICE_PROBE ok=0/1 ...`；失败只告警（写 opslog 可选），**不阻断任何交易腿**。
"""
import argparse
import json
import os
import sqlite3
import sys
from datetime import date, datetime, timedelta


def _connect_ro(path):
    """只读打开：探针绝不能写库（写一次就把审计证据变成自证）。"""
    uri = "file:%s?mode=ro" % path
    conn = sqlite3.connect(uri, uri=True, timeout=5)
    conn.row_factory = sqlite3.Row
    return conn


def run(db_path, days=7, sample_pct=1.0):
    if not os.path.exists(db_path):
        return {"ok": 0, "reason": "db_missing", "db": db_path}
    since = (date.today() - timedelta(days=days)).strftime("%Y-%m-%d")
    conn = _connect_ro(db_path)
    try:
        rows = conn.execute(
            """SELECT id, order_id, code, traded_at, signal_price, signal_kind, signal_price_source
                 FROM fills
                WHERE signal_price_source='exact' AND traded_at >= ?
                ORDER BY id DESC""", (since,)).fetchall()
        total = len(rows)
        if total == 0:
            return {"ok": 0, "reason": "no_exact_fill_in_7d", "since": since}
        bad = [r["id"] for r in rows if not r["signal_price"] or r["signal_price"] <= 0
               or not (r["signal_kind"] or "").strip()]
        if bad:
            return {"ok": 0, "reason": "invalid_rows", "rows": bad[:5], "total": total}
        # 抽样一笔：优先挑能找到委托行的（载体自闭环没有 orders 行，跳过而不是判失败）。
        mism = []
        for r in rows:
            o = conn.execute(
                """SELECT signal_price FROM orders
                    WHERE order_id=? AND COALESCE(signal_price,0)>0 LIMIT 1""",
                (r["order_id"],)).fetchone()
            if o is None:
                continue
            if o["signal_price"] <= 0:
                continue
            diff = abs(r["signal_price"] - o["signal_price"]) / o["signal_price"] * 100
            if diff > sample_pct:
                mism.append({"id": r["id"], "fill": r["signal_price"],
                             "order": o["signal_price"], "diff_pct": round(diff, 3)})
            break  # 只抽一笔：每天一笔足够发现系统性漂移，全量比对是另一件事
        if mism:
            return {"ok": 0, "reason": "price_mismatch", "detail": mism, "total": total}
        return {"ok": 1, "reason": "ok", "total": total, "since": since}
    finally:
        conn.close()


def main(argv=None):
    ap = argparse.ArgumentParser(description="exact signal-price daily probe")
    ap.add_argument("--db", default=os.environ.get("LIVE_DB", "/var/lib/quant-trading-v2/live.db"))
    ap.add_argument("--days", type=int, default=7)
    ap.add_argument("--json", action="store_true")
    args = ap.parse_args(argv)
    res = run(args.db, args.days)
    if args.json:
        print(json.dumps(res, ensure_ascii=False))
    else:
        kv = " ".join("%s=%s" % (k, v) for k, v in res.items())
        print("SIGNAL_PRICE_PROBE " + kv)
    # 退出码恒 0：结论在 ok= 字段里，unit 不该因为"今天没有 exact 成交"变 failed
    # （那会让 timer 每天红一次，真正的劣化反而淹没在噪声里）。告警由日志/读数消费。
    return 0


if __name__ == "__main__":
    sys.exit(main())
