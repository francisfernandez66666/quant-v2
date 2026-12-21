#!/usr/bin/env bash
# §B08-20261220 前端静态可访问性基线门禁（只读，不构建）。
# 规则：<img> 必须有 alt；禁止正数 tabIndex；autoFocus/tabIndex 计数只降不升；
#       禁止 outline:none/0；基线文件缺失即失败。
# 用法：bash scripts/check_web_a11y.sh [--selftest]
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if [ "${1:-}" = "--selftest" ]; then
  TD="$(mktemp -d)"
  trap 'rm -rf "$TD"' EXIT
  mkdir -p "$TD/web/src"
  printf 'export default function A(){ return <div><img src="x" alt="ok" /><button tabIndex={0}>b</button></div> }\n' > "$TD/web/src/ok.jsx"
  printf 'autoFocus 1\ntabIndex 1\n' > "$TD/base.txt"
  A11Y_ROOT="$TD" A11Y_BASELINE="$TD/base.txt" bash "$ROOT/scripts/check_web_a11y.sh" >/dev/null
  printf 'export default function B(){ return <img src="y" /> }\n' > "$TD/web/src/bad.jsx"
  if A11Y_ROOT="$TD" A11Y_BASELINE="$TD/base.txt" bash "$ROOT/scripts/check_web_a11y.sh" >/dev/null 2>&1; then
    echo "WEB_A11Y_SELFTEST_FAIL img_without_alt_not_caught"; exit 1
  fi
  rm "$TD/web/src/bad.jsx"
  printf 'export default function C(){ return <div tabIndex={2}>c</div> }\n' > "$TD/web/src/bad2.jsx"
  if A11Y_ROOT="$TD" A11Y_BASELINE="$TD/base.txt" bash "$ROOT/scripts/check_web_a11y.sh" >/dev/null 2>&1; then
    echo "WEB_A11Y_SELFTEST_FAIL positive_tabindex_not_caught"; exit 1
  fi
  rm "$TD/web/src/bad2.jsx"
  printf 'export default function D(){ return <button autoFocus tabIndex={0}>d</button> }\n' > "$TD/web/src/grow.jsx"
  if A11Y_ROOT="$TD" A11Y_BASELINE="$TD/base.txt" bash "$ROOT/scripts/check_web_a11y.sh" >/dev/null 2>&1; then
    echo "WEB_A11Y_SELFTEST_FAIL baseline_growth_not_caught"; exit 1
  fi
  echo "WEB_A11Y_SELFTEST_OK"
  exit 0
fi
python3 - "$ROOT" <<'PY'
import os, re, sys
from pathlib import Path
root = Path(os.environ.get("A11Y_ROOT") or sys.argv[1])
base_path = Path(os.environ.get("A11Y_BASELINE") or (root / "scripts/web_a11y_baseline.txt"))
if not base_path.is_file():
    print("WEB_A11Y_FAIL missing baseline:", base_path); sys.exit(1)
baseline = {}
for line in base_path.read_text(encoding="utf-8").splitlines():
    line = line.strip()
    if not line or line.startswith("#"):
        continue
    k, v = line.rsplit(None, 1)
    baseline[k] = int(v)
src = root / "web/src"
bad = []
counts = {"autoFocus": 0, "tabIndex": 0}
if src.is_dir():
    for p in sorted(src.rglob("*")):
        if p.suffix not in (".jsx", ".js", ".tsx", ".ts"):
            continue
        if "__tests__" in p.parts or p.name.endswith((".test.js", ".test.jsx")):
            continue
        for i, line in enumerate(p.read_text(encoding="utf-8", errors="replace").splitlines(), 1):
            s = line.strip()
            if s.startswith("//") or s.startswith("*") or s.startswith("/*"):
                continue
            for m in re.finditer(r'tabIndex=\{\s*(\d+)\s*\}', s):
                if int(m.group(1)) > 0:
                    bad.append(f"{p.relative_to(root)}:{i}: positive tabIndex={m.group(1)}")
            for m in re.finditer(r'tabIndex="(\d+)"', s):
                if int(m.group(1)) > 0:
                    bad.append(f"{p.relative_to(root)}:{i}: positive tabIndex={m.group(1)}")
            if re.search(r'outline\s*:\s*(none|0)\b', s):
                bad.append(f"{p.relative_to(root)}:{i}: outline removed")
            counts["autoFocus"] += len(re.findall(r'\bautoFocus\b', s))
            counts["tabIndex"] += len(re.findall(r'\btabIndex\b', s))
# coarse multi-line <img ... /> alt check
if src.is_dir():
    for p in sorted(src.rglob("*.jsx")):
        if "__tests__" in p.parts:
            continue
        text = p.read_text(encoding="utf-8", errors="replace")
        for m in re.finditer(r'<img\b(.*?)/>', text, flags=re.S):
            if "alt=" not in m.group(1):
                line = text[:m.start()].count("\n") + 1
                bad.append(f"{p.relative_to(root)}:{line}: <img> missing alt")
for k, v in counts.items():
    b = baseline.get(k, 0)
    if v > b:
        bad.append(f"a11y baseline exceeded {k}: {v} > {b}")
for b in sorted(set(bad)):
    print("WEB_A11Y_BAD:", b)
if bad:
    print(f"WEB_A11Y_FAIL bad={len(set(bad))}")
    sys.exit(1)
print(f"WEB_A11Y_METRICS autoFocus={counts['autoFocus']} tabIndex={counts['tabIndex']} baseline={len(baseline)}")
print("WEB_A11Y_GATE=OK")
PY
