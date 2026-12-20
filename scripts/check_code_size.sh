#!/usr/bin/env bash
# §B01-20261220 巨型文件冻结增长门禁：
#   - 基线内既有大文件只许下降，不许上升；
#   - 不在基线内的源文件不得超过 2000 行。
# 覆盖 internal/**/*.go、cmd/**/*.go、qmt_gateway/*.py、web/src/**/*.{js,jsx,mjs}。
# 用法：bash scripts/check_code_size.sh [--selftest]
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if [ "${1:-}" = "--selftest" ]; then
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  mkdir -p "$tmp/internal/x"
  seq 1 10 > "$tmp/internal/x/a.go"
  printf 'internal/x/a.go 10\n' > "$tmp/base.txt"
  CODE_SIZE_ROOT="$tmp" CODE_SIZE_BASELINE="$tmp/base.txt" bash "$ROOT/scripts/check_code_size.sh" >/dev/null
  seq 1 11 > "$tmp/internal/x/a.go"
  if CODE_SIZE_ROOT="$tmp" CODE_SIZE_BASELINE="$tmp/base.txt" bash "$ROOT/scripts/check_code_size.sh" >/dev/null 2>&1; then
    echo "CODE_SIZE_SELFTEST_FAIL baseline_growth_not_caught"; exit 1
  fi
  seq 1 2001 > "$tmp/internal/x/b.go"
  seq 1 10 > "$tmp/internal/x/a.go"
  if CODE_SIZE_ROOT="$tmp" CODE_SIZE_BASELINE="$tmp/base.txt" bash "$ROOT/scripts/check_code_size.sh" >/dev/null 2>&1; then
    echo "CODE_SIZE_SELFTEST_FAIL new_file_over_limit_not_caught"; exit 1
  fi
  echo "CODE_SIZE_SELFTEST_OK"
  exit 0
fi
python3 - "$ROOT" <<'PY'
import os, sys
from pathlib import Path
root = Path(os.environ.get("CODE_SIZE_ROOT") or sys.argv[1])
base_path = Path(os.environ.get("CODE_SIZE_BASELINE") or (root / "scripts/code_size_baseline.txt"))
if not base_path.is_file():
    print("CODE_SIZE_FAIL missing baseline:", base_path); sys.exit(1)
baseline = {}
for line in base_path.read_text(encoding="utf-8").splitlines():
    line = line.strip()
    if not line or line.startswith("#"):
        continue
    p, n = line.rsplit(None, 1)
    baseline[p] = int(n)
counts = {}
for base in ("internal", "cmd", "qmt_gateway", "web/src"):
    bdir = root / base
    if not bdir.exists():
        continue
    for dp, dns, fns in os.walk(bdir):
        dns[:] = [d for d in dns if d not in ("node_modules", "__pycache__", "dist", "testdata")]
        rel_dp = str(Path(dp).relative_to(root))
        for fn in fns:
            if base == "qmt_gateway":
                if rel_dp != "qmt_gateway" or not fn.endswith(".py"):
                    continue
            elif base == "web/src":
                if not fn.endswith((".js", ".jsx", ".mjs")):
                    continue
            else:
                if not fn.endswith(".go"):
                    continue
            p = Path(dp) / fn
            with open(p, "rb") as f:
                n = sum(1 for _ in f)
            counts[str(p.relative_to(root))] = n
bad = []
for p, n in sorted(counts.items()):
    if p in baseline:
        if n > baseline[p]:
            bad.append(f"{p}: {n} > baseline {baseline[p]}")
    elif n > 2000:
        bad.append(f"{p}: new file {n} > 2000")
for b in bad:
    print("CODE_SIZE_BAD:", b)
if bad:
    print(f"CODE_SIZE_FAIL bad={len(bad)}")
    sys.exit(1)
top = sorted(((n, p) for p, n in counts.items() if p in baseline), reverse=True)[:5]
print("CODE_SIZE_TOP " + " ".join(f"{p}={n}" for n, p in top))
print(f"CODE_SIZE_OK baseline={len(baseline)} files={len(counts)}")
PY
