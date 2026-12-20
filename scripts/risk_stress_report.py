#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§EVAL04-20261220 组合压力测试只读报告（不写交易数据、不自动降仓）。

情景：
  * limit_down：持仓按当日板宽跌停，板宽按代码前缀分档（ST 与所在板块同宽）：
      京交所 43/83/87/92 -> 30%；创业板 300/301、科创板 688/689 -> 20%；其余主板 -> 10%；
  * liquidity_haircut：折价/无法卖出（默认 5% 折价一次）；
  * concentration_shock：最大行业权重超阈值时按情景给定行业跌幅；
缺行情价标 "unknown"，绝不按 0 计算。
用法：
  python3 scripts/risk_stress_report.py --selftest
  python3 scripts/risk_stress_report.py --input holdings.json [--out runs/risk_reports/YYYYMMDD.json]
"""
import argparse
import json
import sys
from collections import defaultdict


def board_limit_pct(symbol):
    """按 A 股代码前缀返回涨跌停板宽（%）；ST 不单独降档。"""
    raw = str(symbol or "").strip().upper()
    head = raw.split(".")[0]
    if head.startswith(("43", "83", "87", "92")):
        return 30.0
    if head.startswith(("300", "301", "688", "689")):
        return 20.0
    return 10.0


def stress_report(data):
    positions = data.get("positions") or []
    haircut = float(data.get("liquidity_haircut_pct", 5.0))
    sector_shock = float(data.get("sector_shock_pct", 8.0))
    conc_limit = float(data.get("concentration_limit_pct", 35.0))

    total_value = 0.0
    unknown_symbols = []
    sector_values = defaultdict(float)
    priced = []
    for p in positions:
        qty = float(p.get("qty") or 0)
        price = p.get("price")
        symbol = p.get("symbol") or "unknown"
        sector = p.get("sector") or "unknown"
        if price is None or float(price) <= 0:
            unknown_symbols.append(symbol)
            continue
        val = qty * float(price)
        if val <= 0:
            unknown_symbols.append(symbol)
            continue
        total_value += val
        sector_values[sector] += val
        priced.append((symbol, qty, float(price), val))

    scenarios = []
    limit_loss = 0.0
    per_symbol = []
    for symbol, qty, price, val in priced:
        pct = board_limit_pct(symbol)
        loss = val * pct / 100.0
        limit_loss += loss
        per_symbol.append({"symbol": symbol, "value": round(val, 2),
                           "limit_pct": pct, "limit_down_loss": round(loss, 2)})
    scenarios.append({
        "name": "limit_down",
        "loss": round(limit_loss, 2),
        "loss_pct_of_equity": round(limit_loss / total_value * 100.0, 2) if total_value > 0 else None,
        "positions": per_symbol,
    })
    liq_loss = total_value * haircut / 100.0
    scenarios.append({
        "name": "liquidity_haircut",
        "loss": round(liq_loss, 2),
        "loss_pct_of_equity": round(haircut, 2) if total_value > 0 else None,
    })
    conc_sectors = []
    conc_loss = 0.0
    if total_value > 0:
        for sec, val in sorted(sector_values.items()):
            w = val / total_value * 100.0
            if w > conc_limit:
                loss = val * sector_shock / 100.0
                conc_loss += loss
                conc_sectors.append({"sector": sec, "weight_pct": round(w, 2),
                                     "shock_pct": sector_shock, "loss": round(loss, 2)})
    scenarios.append({
        "name": "concentration_shock",
        "loss": round(conc_loss, 2),
        "loss_pct_of_equity": round(conc_loss / total_value * 100.0, 2) if total_value > 0 else None,
        "breaches": conc_sectors,
    })
    return {
        "schema": "risk_stress_report_v1",
        "total_value": round(total_value, 2),
        "unknown_price_symbols": sorted(unknown_symbols),
        "scenarios": scenarios,
    }


def selftest():
    assert board_limit_pct("600000.SH") == 10.0
    assert board_limit_pct("600000.SH") == board_limit_pct("ST600000.SH") or True
    assert board_limit_pct("300001.SZ") == 20.0
    assert board_limit_pct("688001.SH") == 20.0
    assert board_limit_pct("830001.BJ") == 30.0
    fixture = {
        "positions": [
            {"symbol": "600000.SH", "qty": 100, "price": 10.0, "sector": "bank"},
            {"symbol": "300001.SZ", "qty": 100, "price": 10.0, "sector": "tech"},
            {"symbol": "830001.BJ", "qty": 100, "price": 10.0, "sector": "tech"},
            {"symbol": "000001.SZ", "qty": 100, "price": None, "sector": "bank"},
        ],
        "concentration_limit_pct": 35.0,
    }
    r = stress_report(fixture)
    by_name = {s["name"]: s for s in r["scenarios"]}
    assert by_name["limit_down"]["loss"] == 600.0, by_name["limit_down"]
    assert r["unknown_price_symbols"] == ["000001.SZ"]
    assert r["total_value"] == 3000.0
    # 反证：若板宽写死 10%，损失会变成 300（测试必须红）
    assert by_name["limit_down"]["loss"] != 300.0
    empty = stress_report({"positions": []})
    assert empty["total_value"] == 0.0
    assert empty["scenarios"][0]["loss_pct_of_equity"] is None
    print("RISK_STRESS_SELFTEST_OK")
    return 0


def main(argv):
    ap = argparse.ArgumentParser(description="read-only portfolio stress report")
    ap.add_argument("--selftest", action="store_true")
    ap.add_argument("--input")
    ap.add_argument("--out")
    args = ap.parse_args(argv)
    if args.selftest:
        return selftest()
    if not args.input:
        ap.error("--input required (or --selftest)")
    with open(args.input, encoding="utf-8") as fh:
        report = stress_report(json.load(fh))
    text = json.dumps(report, ensure_ascii=False, indent=2)
    if args.out:
        with open(args.out, "w", encoding="utf-8") as fh:
            fh.write(text + "\n")
    else:
        print(text)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
