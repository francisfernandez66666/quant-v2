#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""门禁段内测试调用重复只读清单（GATE_SPEEDUP P2-2，2026-12-29）。

扫描 scripts/verify_changes.sh 的每个段体（非 heredoc、非注释代码行），统计
「同一段内同一 Go 包 / 同一 pytest 文件」的工具链调用次数，按重复次数输出 Top 表，
供 P2「段内测试合并跑」分批施工与回归复核使用。本脚本只读，不写任何文件。

用法：
  python3 scripts/gate_dup_test_audit.py [--top 20] [--gate scripts/verify_changes.sh]
"""
import argparse
import importlib.util
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
SPEC = importlib.util.spec_from_file_location("gate_sections", os.path.join(HERE, "gate_sections.py"))
gs = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(gs)

GO_PKG_RE = re.compile(r"go test\s+(?:[^\n|;&]*?\s)?(\./[A-Za-z0-9_./-]+)")
PYTEST_FILE_RE = re.compile(r"python3\s+-m\s+pytest\s+(?:[^\n|;&]*?\s)?([A-Za-z0-9_./-]+\.py)")


def main():
    ap = argparse.ArgumentParser(add_help=True)
    ap.add_argument("--gate", default=os.path.join(HERE, "verify_changes.sh"))
    ap.add_argument("--top", type=int, default=20)
    args = ap.parse_args()
    lines = gs.read_lines(args.gate)
    mask = gs.heredoc_mask(lines)
    sections, _pe, _funcs = gs.parse(lines)
    go_by_sec = {}
    py_by_sec = {}
    go_total = 0
    py_total = 0
    for sid, start, end, _title in sections:
        gcount = {}
        pcount = {}
        for i in range(start, end):
            if mask[i]:
                continue
            raw = lines[i]
            if raw.lstrip().startswith("#"):
                continue
            for pkg in GO_PKG_RE.findall(raw):
                gcount[pkg] = gcount.get(pkg, 0) + 1
                go_total += 1
            for fpath in PYTEST_FILE_RE.findall(raw):
                pcount[fpath] = pcount.get(fpath, 0) + 1
                py_total += 1
        if gcount:
            go_by_sec[sid] = gcount
        if pcount:
            py_by_sec[sid] = pcount
    go_rows = []
    for sid, counts in go_by_sec.items():
        dup_refs = sum(c for c in counts.values() if c > 1)
        dup_pkgs = sum(1 for c in counts.values() if c > 1)
        if dup_refs > 0:
            go_rows.append((-dup_refs, sid, len(counts), dup_pkgs, dup_refs))
    py_rows = []
    for sid, counts in py_by_sec.items():
        dup_refs = sum(c for c in counts.values() if c > 1)
        dup_files = sum(1 for c in counts.values() if c > 1)
        if dup_refs > 0:
            py_rows.append((-dup_refs, sid, len(counts), dup_files, dup_refs))
    go_rows.sort()
    py_rows.sort()
    print("GATE_DUP_TEST_AUDIT\tSECTIONS\t%d\tGO_REFS\t%d\tPYTEST_REFS\t%d\tGO_DUP_SECTIONS\t%d\tPYTEST_DUP_SECTIONS\t%d"
          % (len(sections), go_total, py_total, len(go_rows), len(py_rows)))
    for rank, (_neg, sid, npkgs, ndup, refs) in enumerate(go_rows[:args.top], 1):
        print("TOP_GO\t%d\t%s\trefs=%d\tpkgs=%d\tdup_pkgs=%d" % (rank, sid, refs, npkgs, ndup))
    for rank, (_neg, sid, nfiles, ndup, refs) in enumerate(py_rows[:args.top], 1):
        print("TOP_PYTEST\t%d\t%s\trefs=%d\tfiles=%d\tdup_files=%d" % (rank, sid, refs, nfiles, ndup))
    print("GATE_DUP_TEST_AUDIT_DONE")
    return 0


if __name__ == "__main__":
    sys.exit(main())
