#!/usr/bin/env bash
# §EVAL07-20261220 安全基线扫描（只读静态）：CSP/Permissions-Policy/HSTS、
# 网关默认回环、仓库无明文私钥/云密钥；输出可审计读数。
# 用法：bash scripts/security_baseline_scan.sh [--selftest]
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if [ "${1:-}" = "--selftest" ]; then
  TD="$(mktemp -d)"; trap 'rm -rf "$TD"' EXIT
  mkdir -p "$TD/deploy/gz-ubuntu"
  printf 'header Content-Security-Policy "default-src '"'"'self'"'"';"\nheader Permissions-Policy "camera=()"\nheader Strict-Transport-Security "max-age=31536000"\n' > "$TD/deploy/gz-ubuntu/Caddyfile"
  SEC_ROOT="$TD" bash "$ROOT/scripts/security_baseline_scan.sh" >/dev/null
  printf 'header Content-Security-Policy "default-src '"'"'self'"'"';"\n' > "$TD/deploy/gz-ubuntu/Caddyfile"
  if SEC_ROOT="$TD" bash "$ROOT/scripts/security_baseline_scan.sh" >/dev/null 2>&1; then
    echo "SEC_BASELINE_SELFTEST_FAIL missing_pp_not_caught"; exit 1
  fi
  echo "SEC_BASELINE_SELFTEST_OK"
  exit 0
fi
python3 - "$ROOT" <<'PY'
import os, re, sys
from pathlib import Path
root = Path(os.environ.get("SEC_ROOT") or sys.argv[1])
bad = []
caddy = root / "deploy/gz-ubuntu/Caddyfile"
if not caddy.is_file():
    bad.append("missing Caddyfile")
else:
    t = caddy.read_text(encoding="utf-8")
    for tok in ("Content-Security-Policy", "default-src 'self'", "Permissions-Policy", "Strict-Transport-Security"):
        if tok not in t:
            bad.append(f"Caddyfile missing {tok}")
# 仓库跟踪文件中不得出现私钥头/云密钥前缀（不扫描 docs/未跟踪目录）
pats = [re.compile(r'-----BEGIN (RSA |EC |OPENSSH )?PRIVATE KEY-----'),
        re.compile(r'\bAKIA[0-9A-Z]{16}\b')]
hits = []
for base in ("internal", "cmd", "qmt_gateway", "scripts", "deploy", "web/src"):
    d = root / base
    if not d.is_dir():
        continue
    for p in d.rglob("*"):
        if not p.is_file() or p.suffix in (".png", ".jpg", ".ico", ".woff2", ".map"):
            continue
        if "node_modules" in p.parts or "dist" in p.parts:
            continue
        try:
            t = p.read_text(encoding="utf-8", errors="ignore")
        except OSError:
            continue
        for pat in pats:
            if pat.search(t):
                hits.append(str(p.relative_to(root)))
for h in sorted(set(hits)):
    bad.append(f"secret-like literal in {h}")
# 网关默认监听不能是 0.0.0.0（按 profile 收敛；静态检查默认值存在 127.0.0.1）
gw = root / "qmt_gateway/gateway.py"
if gw.is_file():
    t = gw.read_text(encoding="utf-8")
    if "127.0.0.1" not in t:
        bad.append("gateway.py missing loopback default")
for b in bad:
    print("SEC_BASELINE_BAD:", b)
if bad:
    print("SEC_BASELINE_FAIL"); sys.exit(1)
print("SEC_BASELINE_OK")
PY
