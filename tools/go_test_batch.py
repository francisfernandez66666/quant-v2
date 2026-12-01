#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""tools/go_test_batch.py — 门禁 go test 合批（2026-12-01，§GATE-FAST-1）。

为什么需要它（实测：全量 -collect 串行约 1 小时，314 次 `go test -count=1` 冷启动是大头）。

做什么：把 verify_changes.sh 里**紧邻**的、同包、同旗标、同重定向/收码形态的
`go test [-race] [-count=1] <pkg> -run '<A>' … || VAR=$?`（含 `\` 续行整块）
合并成一条 `-run 'A|B|C'`。只做机械合并：

  * 必须紧邻（中间只许空行/纯注释行）——任何夹了赋值、静态断言、文件改写的都不合并
    （塞雷反证依赖"每条用例单独变异"，合批只对"只是连续跑用例"的段生效）；
  * 同包同旗标（-race 有无一）同重定向（`>/dev/null 2>&1` 有无一）同收码变量；
  * 合并后 `-run 'A|B|C'`，退出码语义不变（一条命令收同一个 VAR，任一用例红 ⇒ VAR 非 0）。

用法：
  python3 tools/go_test_batch.py scripts/verify_changes.sh          # 干跑
  python3 tools/go_test_batch.py scripts/verify_changes.sh --apply  # 写回
"""

import argparse
import re

# cont = 收码/收尾（`|| VAR=$?` 或 `|| failNNN "..."`，含续行）——合批只对
# **收尾逐字相同**的块生效（一条命令只能带一个收尾，语义不变）。
BLOCK_RE = re.compile(
    r"^(?P<pre>[ \t]*)go test(?P<race> -race)?(?: -count=1)? (?P<pkg>\./\S+)"
    r"(?: -count=1)?(?: -run '(?P<run>[^']*)')?"
    r"(?P<tail>[ \t]*>/dev/null 2>&1)?"
    r"(?P<cont>(?:[ \t]*\\[ \t]*\n)?[ \t]*(?:\|\|[^\n]*)?)[ \t]*\n?"
)


def split_blocks(lines):
    blocks = []
    i = 0
    while i < len(lines):
        j = i
        while j < len(lines) and lines[j].rstrip().endswith('\\'):
            j += 1
        blocks.append((i, j))
        i = j + 1
    return blocks


def is_skippable(line):
    t = line.strip()
    return t == '' or t.startswith('#')


def batch(lines):
    blocks = split_blocks(lines)
    out = []
    merged = 0
    idx = 0
    while idx < len(blocks):
        lo, hi = blocks[idx]
        m = BLOCK_RE.match(''.join(lines[lo:hi + 1]))
        if not m or not m.group('run'):
            out.extend(lines[lo:hi + 1])
            idx += 1
            continue
        group = [m]
        gaps = []
        j = idx + 1
        while j < len(blocks):
            glo, ghi = blocks[j]
            between = lines[blocks[j - 1][1] + 1:glo]
            if not all(is_skippable(x) for x in between):
                break
            m2 = BLOCK_RE.match(''.join(lines[glo:ghi + 1]))
            if (not m2 or not m2.group('run')
                    or m2.group('pkg') != m.group('pkg')
                    or bool(m2.group('race')) != bool(m.group('race'))
                    or (m2.group('tail') or '') != (m.group('tail') or '')
                    or (m2.group('cont') or '') != (m.group('cont') or '')):
                break
            group.append(m2)
            gaps.append(between)
            j += 1
        if len(group) > 1:
            runs = '|'.join(g.group('run') for g in group)
            out.append('%sgo test%s -count=1 %s -run \'%s\'%s%s' % (
                m.group('pre'), m.group('race') or '', m.group('pkg'),
                runs, m.group('tail') or '', m.group('cont') or ''))
            merged += len(group) - 1
            for gtext in gaps[:-1] if gaps else []:
                out.extend(gtext)
            idx = j
        else:
            out.extend(lines[lo:hi + 1])
            idx += 1
    return out, merged


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('path')
    ap.add_argument('--apply', action='store_true')
    args = ap.parse_args()
    src = open(args.path, encoding='utf-8').read()
    out, merged = batch(src.splitlines(True))
    dst = ''.join(out)
    if args.apply:
        if merged:
            open(args.path, 'w', encoding='utf-8').write(dst)
        print('GO_TEST_BATCH applied merged=%d' % merged)
    else:
        print('GO_TEST_BATCH dry-run merged=%d' % merged)
        for a, b in zip(src.splitlines(), dst.splitlines()):
            if a != b:
                print('MERGE ->', b.strip()[:170])
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
