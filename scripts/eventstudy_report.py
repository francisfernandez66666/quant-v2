#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""scripts/eventstudy_report.py -- 事件研究离线报告（2026-12-16 §3.4）。

只做统计与文本/JSON 输出，不参与交易判据、不写生产库。输入为 Go 侧
internal/research/eventstudy 导出的 labels JSON（或由本脚本读取简化 CSV）。
用法：python3 scripts/eventstudy_report.py <labels.json> [out.json]
"""
import json
import sys


def decile_table(labels):
    rows = sorted(labels, key=lambda x: x.get("event", {}).get("score", 0.0))
    bins = [{"bin": i + 1, "n": 0, "sum": 0.0, "win": 0} for i in range(10)]
    n = len(rows)
    if n == 0:
        return []
    for i, r in enumerate(rows):
        b = min(9, i * 10 // n)
        fwd = float(r.get("fwd5_excess") or 0.0)
        bins[b]["n"] += 1
        bins[b]["sum"] += fwd
        if fwd > 0:
            bins[b]["win"] += 1
    out = []
    for b in bins:
        mean = b["sum"] / b["n"] if b["n"] else 0.0
        hit = b["win"] / b["n"] if b["n"] else 0.0
        out.append({"bin": b["bin"], "n": b["n"], "mean_fwd5_excess": mean, "hit_rate": hit})
    return out


def main():
    if len(sys.argv) < 2:
        print("usage: eventstudy_report.py <labels.json> [out.json]")
        return 2
    with open(sys.argv[1], "r", encoding="utf-8") as fh:
        raw = json.load(fh)
    labels = raw.get("labels", []) if isinstance(raw, dict) else (raw or [])
    deciles = decile_table(labels)
    top = deciles[-1] if deciles else {"mean_fwd5_excess": 0.0, "hit_rate": 0.0, "n": 0}
    n_pos = 0
    for d in deciles:
        if float(d.get("mean_fwd5_excess") or 0.0) > 0:
            n_pos += 1
    report = {"n": len(labels), "deciles": deciles,
              "summary": {"top_decile_mean_fwd5_excess": top.get("mean_fwd5_excess", 0.0),
                          "top_decile_hit_rate": top.get("hit_rate", 0.0),
                          "top_decile_n": top.get("n", 0),
                          "positive_deciles": n_pos}}
    text = json.dumps(report, ensure_ascii=False, indent=2)
    if len(sys.argv) > 2:
        with open(sys.argv[2], "w", encoding="utf-8") as fh:
            fh.write(text + "\n")
    print(text)
    return 0


if __name__ == "__main__":
    sys.exit(main())
