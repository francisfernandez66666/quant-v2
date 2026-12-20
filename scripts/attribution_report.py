#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§EVAL08-20261220 绩效归因只读报表（行业/个股贡献，简化口径）。

输入 JSON：
  {"positions": [{"symbol","sector","weight_pct","return_pct"}],
   "benchmark_return_pct": 1.2, "fees": 10.0}
口径：个股贡献(pp) = weight_pct * return_pct / 100；行业贡献按行业求和；
缺失行业标 "unknown"（不猜 0）；空仓/零权重不除零；费用单列（不混入股票选择）。
用法：python3 scripts/attribution_report.py --selftest | --input x.json
"""
import argparse
import json
import sys
from collections import defaultdict


def build_attribution(data):
    positions = data.get("positions") or []
    total_weight = 0.0
    total_return = 0.0
    known_weight = 0.0
    by_sector = defaultdict(float)
    rows = []
    for p in positions:
        w = p.get("weight_pct")
        r = p.get("return_pct")
        sym = p.get("symbol") or "unknown"
        sec = p.get("sector") or "unknown"
        if w is None:
            w = 0.0
        if r is None:
            rows.append({"symbol": sym, "sector": sec, "weight_pct": round(float(w), 4),
                         "return_pct": "unknown", "contribution_pp": "unknown"})
            total_weight += float(w)
            continue
        w = float(w)
        r = float(r)
        total_weight += w
        known_weight += w
        contrib = w * r / 100.0
        total_return += contrib
        by_sector[sec] += contrib
        rows.append({"symbol": sym, "sector": sec, "weight_pct": round(w, 4),
                     "return_pct": round(r, 4), "contribution_pp": round(contrib, 4)})
    sectors = [{"sector": s, "contribution_pp": round(v, 4)}
               for s, v in sorted(by_sector.items())]
    fee = float(data.get("fees") or 0.0)
    return {
        "schema": "attribution_report_v1",
        "portfolio_weight_pct": round(total_weight, 4),
        "known_weight_pct": round(known_weight, 4),
        "portfolio_return_pp": round(total_return, 4),
        "fees": round(fee, 4),
        "net_of_fees_pp": round(total_return - fee, 4),
        "benchmark_return_pct": data.get("benchmark_return_pct"),
        "sector_attribution": sectors,
        "positions": rows,
    }


def selftest():
    fixture = {
        "positions": [
            {"symbol": "600000.SH", "sector": "bank", "weight_pct": 50.0, "return_pct": 10.0},
            {"symbol": "300001.SZ", "sector": "tech", "weight_pct": 30.0, "return_pct": -5.0},
            {"symbol": "000001.SZ", "sector": None, "weight_pct": 20.0, "return_pct": None},
        ],
        "benchmark_return_pct": 1.0,
        "fees": 2.0,
    }
    r = build_attribution(fixture)
    assert r["portfolio_weight_pct"] == 100.0
    assert r["portfolio_return_pp"] == 3.5, r  # 5.0 - 1.5
    assert r["sector_attribution"] == [
        {"sector": "bank", "contribution_pp": 5.0},
        {"sector": "tech", "contribution_pp": -1.5},
    ], r["sector_attribution"]
    assert r["positions"][2]["contribution_pp"] == "unknown"
    assert r["net_of_fees_pp"] == 1.5
    empty = build_attribution({"positions": []})
    assert empty["portfolio_return_pp"] == 0.0
    assert empty["sector_attribution"] == []
    print("ATTRIBUTION_SELFTEST_OK")
    return 0


def main(argv):
    ap = argparse.ArgumentParser(description="read-only performance attribution report")
    ap.add_argument("--selftest", action="store_true")
    ap.add_argument("--input")
    ap.add_argument("--out")
    args = ap.parse_args(argv)
    if args.selftest:
        return selftest()
    if not args.input:
        ap.error("--input required (or --selftest)")
    with open(args.input, encoding="utf-8") as fh:
        report = build_attribution(json.load(fh))
    text = json.dumps(report, ensure_ascii=False, indent=2)
    if args.out:
        with open(args.out, "w", encoding="utf-8") as fh:
            fh.write(text + "\n")
    else:
        print(text)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
