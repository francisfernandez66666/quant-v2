#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""只读汇总 gate_sections.py parallel_units 输出的 TIMING 行（§GATE-SPEEDUP P3-2）。

用法：
  python3 scripts/gate_timing_report.py [parallel.log] [--top 20]

输出：总段数、累计耗时、按状态（exec/cached/unchanged）分布、Top N 最慢段。
只读，不改任何文件。
"""
import argparse
import sys
from collections import defaultdict


def parse_timing(lines):
    rows = []
    for raw in lines:
        line = raw.rstrip("\n")
        if not line.startswith("TIMING\t"):
            continue
        parts = line.split("\t")
        if len(parts) != 5:
            continue
        _tag, sid, ms, rc, status = parts
        try:
            ms_i = int(ms)
            rc_i = int(rc)
        except ValueError:
            continue
        rows.append((sid, ms_i, rc_i, status))
    return rows


def main(argv):
    ap = argparse.ArgumentParser(description="汇总门禁 TIMING 行（只读）")
    ap.add_argument("log", nargs="?", default="parallel.log", help="parallel_units 日志路径")
    ap.add_argument("--top", type=int, default=20, help="输出最慢段数量（默认 20）")
    args = ap.parse_args(argv[1:])
    try:
        with open(args.log, encoding="utf-8", errors="replace") as fh:
            rows = parse_timing(fh)
    except OSError as e:
        sys.stderr.write("gate_timing_report: 读不到 %s：%s\n" % (args.log, e))
        return 1
    if not rows:
        print("GATE_TIMING_REPORT\tSECTIONS\t0\tTOTAL_MS\t0")
        return 0
    total_ms = sum(r[1] for r in rows)
    by_status = defaultdict(lambda: [0, 0])
    for _sid, ms, _rc, status in rows:
        by_status[status][0] += 1
        by_status[status][1] += ms
    print("GATE_TIMING_REPORT\tSECTIONS\t%d\tTOTAL_MS\t%d" % (len(rows), total_ms))
    for status in sorted(by_status):
        count, ms = by_status[status]
        print("STATUS\t%s\t%d\t%d" % (status, count, ms))
    top = sorted(rows, key=lambda r: (-r[1], r[0]))[:max(0, args.top)]
    for rank, (sid, ms, rc, status) in enumerate(top, 1):
        print("TOP\t%d\t%s\t%d\t%d\t%s" % (rank, sid, ms, rc, status))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
