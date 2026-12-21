#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§EVAL04-20261220 组合压力测试只读报告（不写交易数据、不自动降仓）。

情景：
  * limit_down：持仓按当日板宽跌停，板宽按代码前缀分档（ST 与所在板块同宽，没有独立 ST 档）：
      北交所 43/83/87/92 -> 30%；创业板 300/301、科创板 688/689 -> 20%；其余主板 -> 10%；
      `ST`/`*ST` 前缀先剥离再按所属板块判档（ST300001=20%，ST830001=30%，ST600000=10%）。
  * liquidity_haircut：折价/无法卖出（默认 5% 折价一次）；
  * concentration_shock：最大行业权重超阈值时按情景给定行业跌幅；
  * concept_shock：概念集中度冲击（position.concepts 或 concept 聚合，超阈值按概念跌幅）。
缺行情价标 "unknown"，绝不按 0 计算；资金帧只读透传（t_rounds_live.json.funds）。
输出 JSON + Markdown，默认落 `runs/risk_reports/YYYYMMDD.json`；超阈值写 alerts.jsonl 与
可选 textfile 指标（供 Prometheus/Alertmanager 告警）。
用法：
  python3 scripts/risk_stress_report.py --selftest
  python3 scripts/risk_stress_report.py --input holdings.json [--out-dir runs/risk_reports]
  python3 scripts/risk_stress_report.py --data-dir /var/lib/quant-trading-v2
"""
import argparse
import datetime as dt
import json
import os
import sys
from collections import defaultdict

CST = dt.timezone(dt.timedelta(hours=8))


def strip_st_prefix(symbol):
    """剥离 ST/*ST 前缀（含 .SH/.SZ/.BJ 后缀形式），返回纯代码头。"""
    raw = str(symbol or "").strip().upper()
    # 兼容 "ST600000.SH" / "600000.SH" / "*ST300001" / "ST 600000"
    raw = raw.replace(" ", "")
    if raw.startswith("*ST"):
        raw = raw[3:]
    elif raw.startswith("ST"):
        raw = raw[2:]
    return raw.split(".")[0]


def board_limit_pct(symbol):
    """按 A 股代码前缀返回涨跌停板宽（%）；ST 与所在板块同宽，不单独降档。"""
    head = strip_st_prefix(symbol)
    if head.startswith(("43", "83", "87", "92")):
        return 30.0
    if head.startswith(("300", "301", "688", "689")):
        return 20.0
    return 10.0


def _load_funds(data_dir):
    """只读扫描 accounts/*/t_rounds_live.json 的 funds 帧（不改任何文件）。"""
    funds = []
    if not data_dir:
        return funds
    root = os.path.join(data_dir, "accounts")
    if not os.path.isdir(root):
        return funds
    for uid in sorted(os.listdir(root)):
        path = os.path.join(root, uid, "t_rounds_live.json")
        if not os.path.isfile(path):
            continue
        try:
            with open(path, encoding="utf-8") as fh:
                obj = json.load(fh)
        except (OSError, ValueError):
            continue
        f = obj.get("funds") if isinstance(obj, dict) else None
        if isinstance(f, dict):
            item = dict(f)
            item["account"] = uid
            funds.append(item)
    return funds


def load_input(path=None, data_dir=None):
    data = {}
    if path:
        with open(path, encoding="utf-8") as fh:
            data = json.load(fh)
    if data_dir:
        root = os.path.join(data_dir, "accounts")
        funds = _load_funds(data_dir)
        if funds:
            data = dict(data)
            data["funds"] = funds
        pos_path = os.path.join(data_dir, "risk_positions.json")
        if "positions" not in data and os.path.isfile(pos_path):
            try:
                with open(pos_path, encoding="utf-8") as fh:
                    pos = json.load(fh)
                data = dict(data)
                data["positions"] = pos if isinstance(pos, list) else pos.get("positions", [])
            except (OSError, ValueError):
                pass
        # 无显式导出时只读扫描各账号 paper.json 持仓（code/qty/mark/cost_price），不改文件。
        if "positions" not in data and os.path.isdir(root):
            merged = []
            paper_funds = []
            for uid in sorted(os.listdir(root)):
                pp = os.path.join(root, uid, "paper.json")
                if not os.path.isfile(pp):
                    continue
                try:
                    with open(pp, encoding="utf-8") as fh:
                        obj = json.load(fh)
                except (OSError, ValueError):
                    continue
                positions_map = obj.get("positions") if isinstance(obj, dict) else None
                if not isinstance(positions_map, dict):
                    continue
                for code, p in positions_map.items():
                    if not isinstance(p, dict):
                        continue
                    price = p.get("mark") or p.get("cost_price")
                    merged.append({
                        "symbol": p.get("code") or code,
                        "qty": p.get("qty") or 0,
                        "price": price,
                        "sector": p.get("sector") or "unknown",
                        "account": uid,
                    })
                # 纸面持仓必须配纸面权益：否则拿实盘资金帧当分母会算出 >100% 的荒谬损失率。
                eq_hist = obj.get("equity")
                if isinstance(eq_hist, list) and eq_hist:
                    last_eq = eq_hist[-1]
                    if isinstance(last_eq, dict):
                        try:
                            eq_val = float(last_eq.get("value") or 0)
                        except (TypeError, ValueError):
                            eq_val = 0.0
                        if eq_val > 0:
                            paper_funds.append({
                                "account": uid,
                                "source": "paper",
                                "total_asset": eq_val,
                            })
            if merged:
                data = dict(data)
                data["positions"] = merged
                if paper_funds:
                    live_funds = data.get("funds")
                    if isinstance(live_funds, dict):
                        live_funds = [live_funds]
                    data["funds"] = list(live_funds or []) + paper_funds
    return data


def stress_report(data):
    positions = data.get("positions") or []
    haircut = float(data.get("liquidity_haircut_pct", 5.0))
    sector_shock = float(data.get("sector_shock_pct", 8.0))
    concept_shock = float(data.get("concept_shock_pct", sector_shock))
    conc_limit = float(data.get("concentration_limit_pct", 35.0))
    concept_limit = float(data.get("concept_limit_pct", conc_limit))
    funds = data.get("funds") or []
    equity = None
    if isinstance(funds, dict):
        funds = [funds]
    if funds:
        try:
            eq = sum(float(f.get("total_asset") or 0) for f in funds if isinstance(f, dict))
            equity = eq if eq > 0 else None
        except (TypeError, ValueError):
            equity = None

    total_value = 0.0
    unknown_symbols = []
    sector_values = defaultdict(float)
    concept_values = defaultdict(float)
    priced = []
    for p in positions:
        qty = float(p.get("qty") or 0)
        price = p.get("price")
        symbol = p.get("symbol") or "unknown"
        sector = p.get("sector") or p.get("industry") or "unknown"
        concepts = p.get("concepts")
        if concepts is None and p.get("concept"):
            concepts = [p.get("concept")]
        if not concepts:
            concepts = ["unknown"]
        if price is None or float(price) <= 0:
            unknown_symbols.append(symbol)
            continue
        val = qty * float(price)
        if val <= 0:
            unknown_symbols.append(symbol)
            continue
        total_value += val
        sector_values[sector] += val
        for c in concepts:
            concept_values[str(c or "unknown")] += val
        priced.append((symbol, qty, float(price), val))

    denom = equity if equity and equity > 0 else total_value

    def pct_of_equity(loss):
        return round(loss / denom * 100.0, 2) if denom > 0 else None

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
        "loss_pct_of_equity": pct_of_equity(limit_loss),
        "positions": per_symbol,
    })
    liq_loss = total_value * haircut / 100.0
    scenarios.append({
        "name": "liquidity_haircut",
        "loss": round(liq_loss, 2),
        "loss_pct_of_equity": pct_of_equity(liq_loss),
    })

    def concentration(name, values, shock, limit):
        breaches = []
        loss_total = 0.0
        if total_value > 0:
            for key, val in sorted(values.items()):
                w = val / total_value * 100.0
                if w > limit:
                    loss = val * shock / 100.0
                    loss_total += loss
                    breaches.append({"key": key, "weight_pct": round(w, 2),
                                     "shock_pct": shock, "loss": round(loss, 2)})
        return {
            "name": name,
            "loss": round(loss_total, 2),
            "loss_pct_of_equity": pct_of_equity(loss_total),
            "breaches": breaches,
        }

    scenarios.append(concentration("concentration_shock", sector_values, sector_shock, conc_limit))
    scenarios.append(concentration("concept_shock", concept_values, concept_shock, concept_limit))

    max_loss_pct = 0.0
    max_scenario = None
    for s in scenarios:
        v = s.get("loss_pct_of_equity")
        if v is not None and v > max_loss_pct:
            max_loss_pct = v
            max_scenario = s["name"]
    return {
        "schema": "risk_stress_report_v1",
        "generated_at": dt.datetime.now(CST).isoformat(timespec="seconds"),
        "total_value": round(total_value, 2),
        "equity": round(equity, 2) if equity is not None else None,
        "funds": funds,
        "unknown_price_symbols": sorted(unknown_symbols),
        "max_loss_pct_of_equity": max_loss_pct,
        "max_loss_scenario": max_scenario,
        "scenarios": scenarios,
    }


def render_markdown(report):
    lines = [
        "# 组合压力测试日报",
        "",
        f"- 生成时间：{report.get('generated_at')}",
        f"- 持仓市值：{report['total_value']}",
        f"- 权益（资金帧只读透传）：{report.get('equity')}",
        f"- 缺行情标的：{', '.join(report['unknown_price_symbols']) or '无'}",
        "",
        "| 情景 | 损失 | 占权益% | 说明 |",
        "|---|---|---|---|",
    ]
    for s in report["scenarios"]:
        extra = ""
        if s.get("breaches"):
            extra = ", ".join(f"{b['key']}={b['weight_pct']}%" for b in s["breaches"])
        lines.append(f"| {s['name']} | {s['loss']} | {s['loss_pct_of_equity']} | {extra} |")
    lines += ["", "> 只读模拟，不改变实盘风控闸；缺失行情标 unknown 不按 0 计算。", ""]
    return "\n".join(lines)


def write_textfile(path, report):
    max_loss = report.get("max_loss_pct_of_equity") or 0.0
    alert = 1 if report.get("alert") else 0
    ts = int(dt.datetime.now(CST).timestamp())
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        fh.write("# HELP quant_risk_stress_max_loss_pct max scenario loss pct of equity\n")
        fh.write("# TYPE quant_risk_stress_max_loss_pct gauge\n")
        fh.write(f"quant_risk_stress_max_loss_pct {max_loss}\n")
        fh.write("# TYPE quant_risk_stress_alert gauge\n")
        fh.write(f"quant_risk_stress_alert {alert}\n")
        fh.write("# TYPE quant_risk_stress_last_run_timestamp_seconds gauge\n")
        fh.write(f"quant_risk_stress_last_run_timestamp_seconds {ts}\n")
    # node_exporter runs as its own user: 0644 so the textfile collector can read it.
    os.chmod(tmp, 0o644)
    os.replace(tmp, path)


def selftest():
    assert board_limit_pct("600000.SH") == 10.0
    assert board_limit_pct("ST600000.SH") == 10.0
    assert board_limit_pct("*ST600000") == 10.0
    # ST 与所在板块同宽：创业板/科创板 20%，北交所 30%
    assert board_limit_pct("ST300001.SZ") == 20.0
    assert board_limit_pct("*ST688001.SH") == 20.0
    assert board_limit_pct("ST830001.BJ") == 30.0
    assert board_limit_pct("300001.SZ") == 20.0
    assert board_limit_pct("688001.SH") == 20.0
    assert board_limit_pct("830001.BJ") == 30.0
    fixture = {
        "positions": [
            {"symbol": "600000.SH", "qty": 100, "price": 10.0, "sector": "bank",
             "concepts": ["金融"]},
            {"symbol": "300001.SZ", "qty": 100, "price": 10.0, "sector": "tech",
             "concepts": ["科技", "金融"]},
            {"symbol": "ST830001.BJ", "qty": 100, "price": 10.0, "sector": "tech",
             "concepts": ["科技"]},
            {"symbol": "000001.SZ", "qty": 100, "price": None, "sector": "bank"},
        ],
        "concentration_limit_pct": 35.0,
        "funds": [{"total_asset": 5000.0, "cash": 2000.0, "day": "20261220"}],
    }
    r = stress_report(fixture)
    by_name = {s["name"]: s for s in r["scenarios"]}
    # 1000*10% + 1000*20% + 1000*30% = 600
    assert by_name["limit_down"]["loss"] == 600.0, by_name["limit_down"]
    assert r["unknown_price_symbols"] == ["000001.SZ"]
    assert r["total_value"] == 3000.0
    assert r["equity"] == 5000.0
    assert by_name["limit_down"]["loss_pct_of_equity"] == 12.0
    # 反证：若板宽写死 10%，损失会变成 300（测试必须红）
    assert by_name["limit_down"]["loss"] != 300.0
    assert by_name["concept_shock"]["loss"] > 0, by_name["concept_shock"]
    assert "概念" not in "".join(x["name"] for x in r["scenarios"])  # names ASCII
    md = render_markdown(r)
    assert "组合压力测试日报" in md
    empty = stress_report({"positions": []})
    assert empty["total_value"] == 0.0
    assert empty["scenarios"][0]["loss_pct_of_equity"] is None
    print("RISK_STRESS_SELFTEST_OK")
    return 0


def main(argv):
    ap = argparse.ArgumentParser(description="read-only portfolio stress report")
    ap.add_argument("--selftest", action="store_true")
    ap.add_argument("--input")
    ap.add_argument("--data-dir")
    ap.add_argument("--out")
    ap.add_argument("--out-dir", default="runs/risk_reports")
    ap.add_argument("--date", help="report date YYYYMMDD (default: Beijing today)")
    ap.add_argument("--alert-threshold-pct", type=float, default=10.0)
    ap.add_argument("--textfile-dir", default=os.environ.get("RISK_STRESS_TEXTFILE_DIR", ""))
    args = ap.parse_args(argv)
    if args.selftest:
        return selftest()
    if not args.input and not args.data_dir:
        ap.error("--input or --data-dir required (or --selftest)")
    data = load_input(args.input, args.data_dir)
    report = stress_report(data)
    threshold = args.alert_threshold_pct
    report["alert_threshold_pct"] = threshold
    report["alert"] = bool(report["max_loss_pct_of_equity"] > threshold)
    day = args.date or dt.datetime.now(CST).strftime("%Y%m%d")
    report["report_date"] = day
    text = json.dumps(report, ensure_ascii=False, indent=2) + "\n"
    if args.out:
        os.makedirs(os.path.dirname(os.path.abspath(args.out)), exist_ok=True)
        with open(args.out, "w", encoding="utf-8") as fh:
            fh.write(text)
    if args.out_dir:
        os.makedirs(args.out_dir, exist_ok=True)
        with open(os.path.join(args.out_dir, day + ".json"), "w", encoding="utf-8") as fh:
            fh.write(text)
        with open(os.path.join(args.out_dir, day + ".md"), "w", encoding="utf-8") as fh:
            fh.write(render_markdown(report))
        if report["alert"]:
            with open(os.path.join(args.out_dir, "alerts.jsonl"), "a", encoding="utf-8") as fh:
                fh.write(json.dumps({
                    "date": day,
                    "max_loss_pct_of_equity": report["max_loss_pct_of_equity"],
                    "max_loss_scenario": report["max_loss_scenario"],
                    "threshold_pct": threshold,
                }, ensure_ascii=False) + "\n")
    if args.textfile_dir:
        write_textfile(os.path.join(args.textfile_dir, "quant_risk_stress.prom"), report)
    if not args.out and not args.out_dir:
        print(text)
    print(f"RISK_STRESS_REPORT=OK date={day} max_loss_pct={report['max_loss_pct_of_equity']} "
          f"alert={report['alert']}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
