#!/usr/bin/env bash
# §EVAL07-20261220 审计异地配置静态检查：rsyslog omfwd 目标非占位/非本机，且不采集明文凭据。
# 用法：bash scripts/audit_offsite_check.sh [--selftest]
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CONF="${OFFSITE_CONF:-$ROOT/deploy/gz-ubuntu/rsyslog-offsite.conf}"
ALLOW_TEMPLATE="${OFFSITE_ALLOW_TEMPLATE:-0}"
if [ "${1:-}" = "--template" ]; then ALLOW_TEMPLATE=1; fi
if [ "${1:-}" = "--selftest" ]; then
  TD="$(mktemp -d)"; trap 'rm -rf "$TD"' EXIT
  printf 'action(type="omfwd" target="10.77.0.9" port="6514" protocol="tcp")\n' > "$TD/ok.conf"
  OFFSITE_CONF="$TD/ok.conf" bash "$ROOT/scripts/audit_offsite_check.sh" >/dev/null
  printf 'action(type="omfwd" target="127.0.0.1" port="514" protocol="udp")\n' > "$TD/bad.conf"
  if OFFSITE_CONF="$TD/bad.conf" bash "$ROOT/scripts/audit_offsite_check.sh" >/dev/null 2>&1; then
    echo "AUDIT_OFFSITE_SELFTEST_FAIL loopback_not_caught"; exit 1
  fi
  echo "AUDIT_OFFSITE_SELFTEST_OK"
  exit 0
fi
python3 - "$CONF" "$ALLOW_TEMPLATE" <<'PY'
import re, sys
from pathlib import Path
p = Path(sys.argv[1])
allow_template = sys.argv[2] == "1"
if not p.is_file():
    print("AUDIT_OFFSITE_FAIL missing", p); sys.exit(1)
t = p.read_text(encoding="utf-8")
bad = []
if "omfwd" not in t and "@@" not in t:
    bad.append("no omfwd/@@ remote forward")
m = re.search(r'target="([^"]+)"', t) or re.search(r'@@([^\s:]+)', t)
if not m:
    bad.append("no remote target")
else:
    host = m.group(1)
    if host.startswith("__"):
        if not allow_template:
            bad.append(f"target placeholder not replaced: {host}")
    elif host in ("127.0.0.1", "localhost", "::1"):
        bad.append(f"target not offsite: {host}")
if re.search(r'(?i)(password|token|secret|authorization)\s*[:=]\s*[^\s_<]', t):
    bad.append("config contains credential-like literal")
for b in bad:
    print("AUDIT_OFFSITE_BAD:", b)
if bad:
    print("AUDIT_OFFSITE_FAIL"); sys.exit(1)
print("AUDIT_OFFSITE_TEMPLATE=OK" if allow_template and "__OFFSITE_SYSLOG_HOST__" in t else "AUDIT_OFFSITE_OK")
PY
