#!/usr/bin/env bash
# §B08-20261220 前端产物预算门禁 + XSS 危险 API 负锁（只读，不构建）。
# 用法：bash scripts/check_web_bundle_size.sh [--dist web/dist] [--selftest]
# 退出码：0 合规；1 超预算或命中危险 API；2 参数/缺产物。
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST="$ROOT/web/dist"
BUDGET="$ROOT/scripts/web_bundle_budget.json"
SELFTEST=0
while [ $# -gt 0 ]; do
  case "$1" in
    --dist) DIST="${2:-}"; shift ;;
    --budget) BUDGET="${2:-}"; shift ;;
    --selftest) SELFTEST=1 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
  shift
done

check_dist() {
  python3 - "$1" "$2" <<'PY'
import gzip, json, sys
from pathlib import Path
dist, budget_path = Path(sys.argv[1]), Path(sys.argv[2])
b = json.loads(budget_path.read_text(encoding="utf-8"))
if not dist.is_dir():
    print("WEB_BUNDLE_FAIL missing dist:", dist)
    sys.exit(1)
files = [p for p in dist.rglob("*") if p.is_file()]
raw = sum(p.stat().st_size for p in files)
gz = sum(len(gzip.compress(p.read_bytes(), compresslevel=9)) for p in files)
js = [p for p in files if p.suffix == ".js"]
js_raw = sum(p.stat().st_size for p in js)
largest_js = max((p.stat().st_size for p in js), default=0)
bad = []
if len(files) > b["max_files"]:
    bad.append(f"files {len(files)} > {b['max_files']}")
if raw > b["max_raw_bytes"]:
    bad.append(f"raw_bytes {raw} > {b['max_raw_bytes']}")
if gz > b["max_gzip_bytes"]:
    bad.append(f"gzip_bytes {gz} > {b['max_gzip_bytes']}")
if js_raw > b["max_js_raw_bytes"]:
    bad.append(f"js_raw_bytes {js_raw} > {b['max_js_raw_bytes']}")
if largest_js > b["max_largest_js_raw_bytes"]:
    bad.append(f"largest_js_raw_bytes {largest_js} > {b['max_largest_js_raw_bytes']}")
for x in bad:
    print("WEB_BUNDLE_BAD:", x)
print(f"WEB_BUNDLE_METRICS files={len(files)} raw={raw} gzip={gz} js_raw={js_raw} largest_js={largest_js}")
sys.exit(1 if bad else 0)
PY
}

check_dangerous() {
  python3 - "$1" "$2" <<'PY'
import json, sys
from pathlib import Path
src = Path(sys.argv[1])
b = json.loads(Path(sys.argv[2]).read_text(encoding="utf-8"))
pats = b["dangerous_api_lock"]["patterns"]
hits = []
for p in src.rglob("*"):
    if p.suffix not in (".js", ".jsx", ".ts", ".tsx"):
        continue
    if "__tests__" in p.parts or p.name.endswith(".test.js") or p.name.endswith(".test.jsx"):
        continue
    for i, line in enumerate(p.read_text(encoding="utf-8", errors="replace").splitlines(), 1):
        s = line.strip()
        if s.startswith("//") or s.startswith("*") or s.startswith("/*"):
            continue
        for pat in pats:
            if pat in s:
                hits.append(f"{p.relative_to(src.parent)}:{i}: {pat}")
for h in hits:
    print("WEB_DANGEROUS_API:", h)
sys.exit(1 if hits else 0)
PY
}

if [ "$SELFTEST" = "1" ]; then
  TD="$(mktemp -d)"
  trap 'rm -rf "$TD"' EXIT
  mkdir -p "$TD/dist/assets" "$TD/src"
  printf 'console.log(1)\n' > "$TD/dist/assets/a.js"
  printf 'ok\n' > "$TD/src/ok.jsx"
  printf '{"max_files":10,"max_raw_bytes":100,"max_gzip_bytes":100,"max_js_raw_bytes":100,"max_largest_js_raw_bytes":100,"dangerous_api_lock":{"patterns":["innerHTML"]}}\n' > "$TD/budget.json"
  if ! check_dist "$TD/dist" "$TD/budget.json" >/dev/null || ! check_dangerous "$TD/src" "$TD/budget.json" >/dev/null; then
    echo "WEB_BUNDLE_SELFTEST_FAIL positive fixture rejected"; exit 1
  fi
  python3 -c "print('x'*200)" > "$TD/dist/assets/big.js"
  if check_dist "$TD/dist" "$TD/budget.json" >/dev/null; then
    echo "WEB_BUNDLE_SELFTEST_FAIL over-budget fixture passed"; exit 1
  fi
  printf 'const x = el.innerHTML;\n' > "$TD/src/bad.jsx"
  if check_dangerous "$TD/src" "$TD/budget.json" >/dev/null; then
    echo "WEB_BUNDLE_SELFTEST_FAIL dangerous api fixture passed"; exit 1
  fi
  echo "WEB_BUNDLE_SELFTEST_OK"
  exit 0
fi

FAILED=0
check_dist "$DIST" "$BUDGET" || FAILED=1
check_dangerous "$ROOT/web/src" "$BUDGET" || FAILED=1
if [ "$FAILED" != "0" ]; then
  echo "WEB_BUNDLE_GATE=FAIL"
  exit 1
fi
echo "WEB_BUNDLE_GATE=OK"
