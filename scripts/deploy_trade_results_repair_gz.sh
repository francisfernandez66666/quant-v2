#!/usr/bin/env bash
# deploy_trade_results_repair_gz.sh — 补齐 HEAD 同源的 trade-results-repair Linux/amd64 二进制。
# 用法：bash scripts/deploy_trade_results_repair_gz.sh [local_binary] [--commit=<sha>]
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
LOCAL="${1:-/tmp/trade-results-repair-562adb58}"
COMMIT="$(git -C "$ROOT" rev-parse --short HEAD)"
[ -f "$LOCAL" ] || { echo "DEPLOY_ABORT reason=local_binary_missing path=$LOCAL"; exit 1; }
LOCAL_SHA="$(shasum -a 256 "$LOCAL" | awk '{print $1}')"
echo "LOCAL_COMMIT=$COMMIT LOCAL_SHA=$LOCAL_SHA"
scp -q "$LOCAL" gz:/tmp/trade-results-repair.new || { echo "DEPLOY_ABORT reason=scp_failed"; exit 1; }
PY=$(cat <<'PY'
import os, shutil, subprocess, sys
SRC = "/tmp/trade-results-repair.new"
DST = "/opt/quant/trade-results-repair"
BAK = "/var/backups/quant/trade-results-repair-pre-fix-attrib"
os.makedirs(BAK, exist_ok=True)
shutil.copy2(DST, os.path.join(BAK, os.path.basename(DST)))
subprocess.run(["install", "-o", "root", "-g", "root", "-m", "0755", SRC, DST], check=True)
out = subprocess.run([DST, "-h"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True).stdout
need = ["-fix-attrib", "-all-users", "-backup-dir", "-rollback", "-user"]
missing = [t for t in need if t not in out]
print("DEPLOY_REMOTE_SHA=" + subprocess.check_output(["sha256sum", DST], text=True).split()[0])
print("FIX_ATTRIB_FLAGS=" + ("OK" if not missing else "MISSING:" + ",".join(missing)))
sys.exit(1 if missing else 0)
PY
)
B64=$(printf '%s' "$PY" | base64 | tr -d '\n')
ssh -o BatchMode=yes -o ConnectTimeout=10 gz "sudo -n python3 -c \"import base64;exec(base64.b64decode('$B64'))\""
