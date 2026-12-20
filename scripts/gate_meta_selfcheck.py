#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§B02-20261220 门禁元自检：新段（默认 §369 起）必须自带收口闸与自指锚。

为什么单独写：`verify_changes.sh` 的历史段很多是"只喊不拦"（打印 FAIL 但末尾没有
`[ "${B<id>_FAILED:-0}" = "0" ] || exit 1`），或者没有 `ok - §<id>` 行导致 §111 读数
无法点名。本脚本只读扫描，不改门禁脚本；新段一旦漏收口，元自检直接判红。

用法：
  python3 scripts/gate_meta_selfcheck.py [--start 369] [--gate scripts/verify_changes.sh]
  python3 scripts/gate_meta_selfcheck.py --selftest   # 负向反证：删收口必须判红
"""
import argparse
import re
import sys
import tempfile
from pathlib import Path

HEAD_RE = re.compile(r'^echo "==>\s+(\d+)\s')
END_MARK = 'echo "==> 全部通过"'


HEREDOC_RE = re.compile(r"<<-?\s*['\"]?([A-Za-z_][A-Za-z0-9_]*)['\"]?")


def split_sections(text):
    lines = text.splitlines()
    starts = []
    heredoc = None
    for i, line in enumerate(lines):
        if heredoc is not None:
            if line.strip() == heredoc:
                heredoc = None
            continue
        if not line.lstrip().startswith("#"):
            m = HEREDOC_RE.search(line)
            if m:
                heredoc = m.group(1)
        hm = HEAD_RE.match(line)
        if hm:
            starts.append((i, int(hm.group(1))))
    out = {}
    for idx, (ln, sid) in enumerate(starts):
        end = starts[idx + 1][0] if idx + 1 < len(starts) else len(lines)
        out[sid] = "\n".join(lines[ln:end])
    return out


def check(gate_text, start):
    sections = split_sections(gate_text)
    if not sections:
        return ["no sections parsed"]
    bad = []
    for sid in sorted(sections):
        if sid < start:
            continue
        body = sections[sid]
        req = [f"fail{sid}", f"B{sid}_FAILED", f"CNT{sid}",
               f'[ "${{B{sid}_FAILED:-0}}" = "0" ] || exit 1', f"ok - §{sid}"]
        for tok in req:
            if tok not in body:
                bad.append(f"§{sid} missing {tok}")
        if "| grep -q" in body:
            bad.append(f"§{sid} uses forbidden '| grep -q' (use grep_q)")
        if f"echo \"==> {sid} " not in body:
            bad.append(f"§{sid} header malformed")
    # 新段必须整体位于“全部通过”之前
    pos_end = gate_text.rfind(END_MARK)
    if pos_end < 0:
        bad.append("missing 全部通过 marker")
    else:
        for sid in sorted(sections):
            if sid >= start:
                head = gate_text.find(f'echo "==> {sid} ')
                if head > pos_end:
                    bad.append(f"§{sid} appears after 全部通过")
    return bad


def main(argv):
    ap = argparse.ArgumentParser()
    ap.add_argument("--start", type=int, default=369)
    ap.add_argument("--gate", default="scripts/verify_changes.sh")
    ap.add_argument("--selftest", action="store_true")
    args = ap.parse_args(argv[1:])
    if args.selftest:
        good = '''echo "==> 900 §SELFTEST ..."\nCNT900=0\nB900_FAILED=0\nfail900() { B900_FAILED=1; }\n[ "${B900_FAILED:-0}" = "0" ] || exit 1\necho "ok - §900 selftest"\necho "==> 全部通过"\n'''
        bad = good.replace('fail900() { B900_FAILED=1; }\n', '')
        bad = bad.replace('[ "${B900_FAILED:-0}" = "0" ] || exit 1\n', '')
        bad = bad.replace('ok - §900 selftest', 'ok - selftest')
        with tempfile.TemporaryDirectory() as td:
            p = Path(td) / "gate.sh"
            p.write_text(good, encoding="utf-8")
            if check(p.read_text(encoding="utf-8"), 369):
                print("GATE_META_SELFTEST_FAIL good_fixture_flagged")
                return 1
            p.write_text(bad, encoding="utf-8")
            if not check(p.read_text(encoding="utf-8"), 369):
                print("GATE_META_SELFTEST_FAIL bad_fixture_passed")
                return 1
        print("GATE_META_SELFTEST_OK")
        return 0
    gate = Path(args.gate)
    if not gate.is_file():
        print("GATE_META_FAIL missing", gate)
        return 1
    bad = check(gate.read_text(encoding="utf-8"), args.start)
    for b in bad:
        print("GATE_META_BAD:", b)
    if bad:
        print(f"GATE_META_FAIL bad={len(bad)}")
        return 1
    print(f"GATE_META_OK start=§{args.start}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
