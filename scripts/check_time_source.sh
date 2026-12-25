#!/usr/bin/env bash
# §B03-20261220 / §414-20261225 check_time_source.sh — 时间源收口静态检查（非测试 Go 文件）。
# 规则：
#   1) 禁止用 time.Local 解析/判日期（北京墙钟一律走 cntime.Loc）；仅允许进程启动时
#      `time.Local = loc` 的时区加固与启动日志 `time.Local.String()` 两项白名单。
#   2) 禁止 time.ParseInLocation(..., time.Local)。
#   3) 非测试 time.Now() 按包冻结基线（scripts/time_now_baseline.txt），只许下降不许上升。
#   4) §414：禁止 time.Now() 直接产北京墙钟/日期（.Format / 日期运算 / TradingDayDate|beijingDayOf 包裹），
#      统一走 cntime.Now()/DayOf/DayCompactOf；显式 .UTC() 与计时/epoch（INSTANT）保留。
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
BASELINE="$ROOT/scripts/time_now_baseline.txt"
python3 - "$ROOT" "$BASELINE" <<'PY'
import os, re, sys
root, baseline = sys.argv[1], sys.argv[2]
allowed_local = [
    re.compile(r'\btime\.Local\s*=\s*loc\b'),
    re.compile(r'\btime\.Local\.String\(\)'),
]
bad_local = []
bad_parse = []
bad_format = []
bad_dateop = []
bad_td = []
now_counts = {}
fmt_re = re.compile(r'\btime\.Now\(\)\.(?!UTC\(\))(?:[A-Za-z]+\([^;]*\)|[A-Za-z]+)*\.Format\(')
dateop_re = re.compile(r'\btime\.Now\(\)\.(?:AddDate|Year|Month|Day|Hour|Minute|Weekday|ISOWeek|Clock|Date)\(')
td_re = re.compile(r'\b(?:TradingDayDate|beijingDayOf)\s*\(\s*time\.Now\(\)\s*\)')
for base in ('internal', 'cmd'):
    for dirpath, _, files in os.walk(os.path.join(root, base)):
        if '/.' in dirpath or 'node_modules' in dirpath:
            continue
        for fn in files:
            if not fn.endswith('.go') or fn.endswith('_test.go'):
                continue
            p = os.path.join(dirpath, fn)
            rel = os.path.relpath(p, root)
            src = open(p, encoding='utf-8').read()
            # 去注释（粗略但足够：只用于时间源扫描）
            src = re.sub(r'/\*.*?\*/', '', src, flags=re.S)
            code = '\n'.join(l.split('//')[0] for l in src.splitlines())
            for i, line in enumerate(code.splitlines(), 1):
                if 'time.Local' in line:
                    if any(r.search(line) for r in allowed_local):
                        continue
                    bad_local.append(f'{rel}:{i}: {line.strip()}')
                if 'time.ParseInLocation' in line and 'time.Local' in line:
                    bad_parse.append(f'{rel}:{i}: {line.strip()}')
                if re.search(r'\btime\.Now\(\)', line):
                    pkg = os.path.dirname(rel).replace(os.sep, '/')
                    now_counts[pkg] = now_counts.get(pkg, 0) + 1
                    if fmt_re.search(line):
                        bad_format.append(f'{rel}:{i}: {line.strip()}')
                    if dateop_re.search(line):
                        bad_dateop.append(f'{rel}:{i}: {line.strip()}')
                    if td_re.search(line):
                        bad_td.append(f'{rel}:{i}: {line.strip()}')
base_counts = {}
if os.path.exists(baseline):
    for ln in open(baseline, encoding='utf-8'):
        ln = ln.strip()
        if not ln or ln.startswith('#'):
            continue
        k, v = ln.rsplit(' ', 1)
        base_counts[k] = int(v)
grow = []
for k, v in sorted(now_counts.items()):
    b = base_counts.get(k, 0)
    if v > b:
        grow.append(f'{k}: {v} > baseline {b}')
print(f'TIME_LOCAL_BAD={len(bad_local)} TIME_PARSE_LOCAL_BAD={len(bad_parse)} '
      f'TIME_NOW_FORMAT_BAD={len(bad_format)} TIME_NOW_DATEOP_BAD={len(bad_dateop)} '
      f'TIME_NOW_TRADINGDAY_BAD={len(bad_td)} '
      f'TIME_NOW_TOTAL={sum(now_counts.values())} TIME_NOW_BASELINE={sum(base_counts.values())}')
if bad_local:
    print('BAD_TIME_LOCAL:')
    print('\n'.join(bad_local))
if bad_parse:
    print('BAD_PARSE_IN_LOCATION_LOCAL:')
    print('\n'.join(bad_parse))
if bad_format:
    print('BAD_TIME_NOW_FORMAT:')
    print('\n'.join(bad_format))
if bad_dateop:
    print('BAD_TIME_NOW_DATEOP:')
    print('\n'.join(bad_dateop))
if bad_td:
    print('BAD_TIME_NOW_TRADINGDAY:')
    print('\n'.join(bad_td))
if grow:
    print('TIME_NOW_BASELINE_EXCEEDED:')
    print('\n'.join(grow))
if bad_local or bad_parse or bad_format or bad_dateop or bad_td or grow:
    sys.exit(1)
print('TIME_SOURCE_OK')
PY
